package tmcl

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// Boot / firmware-update command opcodes (TMCL bootloader commands).
const (
	CmdBootEraseAll    byte = 200 // Erase entire firmware flash area
	CmdBootWriteBuffer byte = 201 // Write 4 bytes into the page buffer
	CmdBootWritePage   byte = 202 // Commit the current page buffer to flash
	CmdBootGetChecksum byte = 203 // Retrieve CRC/checksum of uploaded data
	CmdBootStartAppl   byte = 205 // Start the uploaded firmware (no reply)
	CmdBootGetInfo     byte = 206 // Query bootloader memory parameters
	CmdBootWriteLength byte = 208 // Write firmware length / checksum record
	CmdBoot            byte = 242 // Switch device into bootloader mode (no reply)
)

// BootGetInfoType selects which memory parameter to query with CmdBootGetInfo.
type BootGetInfoType byte

const (
	BootInfoPageSize     BootGetInfoType = 0 // Flash page size in bytes
	BootInfoStartAddress BootGetInfoType = 1 // First writable flash address
	BootInfoMemorySize   BootGetInfoType = 2 // Total writable flash size
)

// FirmwareUploadOptions configures the upload behaviour.
type FirmwareUploadOptions struct {
	// BootTimeout is the maximum time to wait for the bootloader to become
	// ready after the BOOT command has been issued. Defaults to 5 s.
	BootTimeout time.Duration

	// BootRetryInterval is the pause between probe attempts. Defaults to 200 ms.
	BootRetryInterval time.Duration

	// Progress, when non-nil, is called repeatedly during the page-write
	// phase. written / total expresses bytes written so far.
	Progress func(written, total int)
}

func (o *FirmwareUploadOptions) bootTimeout() time.Duration {
	if o != nil && o.BootTimeout > 0 {
		return o.BootTimeout
	}

	return 5 * time.Second
}

func (o *FirmwareUploadOptions) bootRetryInterval() time.Duration {
	if o != nil && o.BootRetryInterval > 0 {
		return o.BootRetryInterval
	}

	return 200 * time.Millisecond
}

// IsInBootloaderMode reports whether the device is already running the
// bootloader. It uses the firmware-version string: if it contains the letter
// 'B' (e.g. "351B445") the device is in bootloader mode.
func (q *TMCL) IsInBootloaderMode() (bool, error) {
	v, err := q.GetFirmwareVersion()
	if err != nil {
		return false, err
	}

	return strings.ContainsRune(strings.ToUpper(v), 'B'), nil
}

// EnterBootloaderMode sends the magic BOOT command that puts the device into
// bootloader mode. The device does not reply to this command.
func (q *TMCL) EnterBootloaderMode() error {
	// The bootloader only accepts BOOT with this fixed key: type 0x81, motor 0x92,
	// value 0xA3B4C5D6.
	const bootMagic = int32(-1546188330)

	return q.ExecNoReply(CmdBoot, 0x81, 0x92, bootMagic)
}

// WaitForBootloader keeps polling GetFirmwareVersion until the device
// reports bootloader mode or the deadline is exceeded.
func (q *TMCL) WaitForBootloader(opts *FirmwareUploadOptions) error {
	deadline := time.Now().Add(opts.bootTimeout())
	interval := opts.bootRetryInterval()

	for time.Now().Before(deadline) {
		ok, err := q.IsInBootloaderMode()
		if err == nil && ok {
			return nil
		}

		time.Sleep(interval)
	}

	return errors.New("timeout waiting for bootloader mode")
}

// FlashFirmwareFile parses an Intel HEX file from disk and uploads it to the
// device via the TMCL bootloader protocol.
func (q *TMCL) FlashFirmwareFile(hexFilePath string, opts *FirmwareUploadOptions) error {
	f, err := os.Open(hexFilePath)
	if err != nil {
		return fmt.Errorf("open hex file: %w", err)
	}
	defer f.Close()

	return q.FlashFirmware(f, opts)
}

// FlashFirmware reads an Intel HEX image from r and flashes it to the device:
//  1. Parse and validate the HEX file.
//  2. Enter bootloader mode if not already there.
//  3. Query bootloader memory parameters (page size, start address, total size).
//  4. Erase existing firmware.
//  5. Write new firmware word-by-word into the page buffer, flushing each page.
//  6. Verify checksum.
//  7. Write firmware length and checksum records.
//  8. Start the new firmware.
func (q *TMCL) FlashFirmware(r io.Reader, opts *FirmwareUploadOptions) error {
	img, err := parseIntelHex(r)
	if err != nil {
		return fmt.Errorf("parse intel hex: %w", err)
	}

	startAddr := img.startAddr
	length := uint32(len(img.data))
	endAddr := startAddr + length
	checksum := img.checksum()

	inBoot, err := q.IsInBootloaderMode()
	if err != nil {
		return fmt.Errorf("check bootloader mode: %w", err)
	}

	if !inBoot {
		if err := q.EnterBootloaderMode(); err != nil {
			return fmt.Errorf("enter bootloader: %w", err)
		}

		// The device restarts into the bootloader and does not answer meanwhile.
		time.Sleep(500 * time.Millisecond)

		if err := q.WaitForBootloader(opts); err != nil {
			return err
		}
	}

	// Give the bootloader time to settle before its first command.
	time.Sleep(time.Second)

	pageSize, err := q.bootGetInfo(BootInfoPageSize)
	if err != nil {
		return fmt.Errorf("BOOT_GET_INFO (page size): %w", err)
	}

	memStart, err := q.bootGetInfo(BootInfoStartAddress)
	if err != nil {
		return fmt.Errorf("BOOT_GET_INFO (start address): %w", err)
	}

	if _, err := q.bootGetInfo(BootInfoMemorySize); err != nil {
		return fmt.Errorf("BOOT_GET_INFO (memory size): %w", err)
	}

	if pageSize == 0 || (pageSize&(pageSize-1)) != 0 {
		return fmt.Errorf("bootloader reported non-power-of-two page size: %d", pageSize)
	}

	if startAddr != memStart {
		return fmt.Errorf(
			"firmware start address 0x%08X does not match bootloader start address 0x%08X",
			startAddr, memStart,
		)
	}

	if _, err := q.Exec(CmdBootEraseAll, 0, 0, 0); err != nil {
		return fmt.Errorf("BOOT_ERASE_ALL: %w", err)
	}

	if err := q.writePages(img, pageSize, opts); err != nil {
		return err
	}

	gotChecksum, err := q.Exec(CmdBootGetChecksum, 0, 0, int32(endAddr-1))
	if err != nil {
		return fmt.Errorf("BOOT_GET_CHECKSUM: %w", err)
	}

	if uint32(gotChecksum) != checksum {
		return fmt.Errorf(
			"checksum mismatch: expected 0x%08X, device reported 0x%08X",
			checksum, uint32(gotChecksum),
		)
	}

	if _, err := q.Exec(CmdBootWriteLength, 0, 0, int32(length)); err != nil {
		return fmt.Errorf("BOOT_WRITE_LENGTH (length): %w", err)
	}

	if _, err := q.Exec(CmdBootWriteLength, 1, 0, int32(checksum)); err != nil {
		return fmt.Errorf("BOOT_WRITE_LENGTH (checksum): %w", err)
	}

	return q.ExecNoReply(CmdBootStartAppl, 0, 0, 0)
}

func (q *TMCL) bootGetInfo(t BootGetInfoType) (uint32, error) {
	v, err := q.Exec(CmdBootGetInfo, byte(t), 0, 0)
	if err != nil {
		return 0, err
	}

	return uint32(v), nil
}

// writePages fills the bootloader's page buffer with BOOT_WRITE_BUFFER, one little-endian
// 32-bit word at a time, and commits each page with BOOT_WRITE_PAGE once the next word
// belongs to another page.
func (q *TMCL) writePages(img *hexImage, pageSize uint32, opts *FirmwareUploadOptions) error {
	startAddr := img.startAddr
	endAddr := startAddr + uint32(len(img.data))
	total := len(img.data)

	writePage := func(page uint32) error {
		// Address 0 holds the bootloader itself.
		if page == 0 {
			return errors.New("refusing to write page at address 0")
		}

		if _, err := q.Exec(CmdBootWritePage, 0, 0, int32(page)); err != nil {
			return fmt.Errorf("BOOT_WRITE_PAGE 0x%08X: %w", page, err)
		}

		return nil
	}

	currentPage := startAddr / pageSize * pageSize
	dirty := false

	for addr := startAddr; addr < endAddr; addr += 4 {
		page := addr / pageSize * pageSize
		if page != currentPage {
			if dirty {
				if err := writePage(currentPage); err != nil {
					return err
				}
			}

			currentPage = page
			dirty = false
		}

		idx := addr - startAddr
		word := int32(uint32(img.byteAt(idx+3))<<24 | uint32(img.byteAt(idx+2))<<16 |
			uint32(img.byteAt(idx+1))<<8 | uint32(img.byteAt(idx)))

		// The bootloader takes the word's offset within the page in the type and motor fields.
		dwordOffset := (addr - page) / 4

		if _, err := q.Exec(CmdBootWriteBuffer, byte(dwordOffset%256), byte(dwordOffset/256), word); err != nil {
			return fmt.Errorf("BOOT_WRITE_BUFFER addr=0x%08X: %w", addr, err)
		}

		dirty = true

		if opts != nil && opts.Progress != nil {
			opts.Progress(min(int(idx)+4, total), total)
		}
	}

	if dirty {
		return writePage(currentPage)
	}

	return nil
}

// hexImage holds the contiguous byte slice decoded from an Intel HEX file.
// Gaps between HEX records are zero-filled.
type hexImage struct {
	startAddr uint32
	data      []byte
}

// byteAt returns the byte at offset i relative to startAddr; 0x00 if out of range.
func (h *hexImage) byteAt(i uint32) byte {
	if i >= uint32(len(h.data)) {
		return 0x00
	}

	return h.data[i]
}

// checksum computes the 32-bit additive checksum the bootloader reports for the image.
func (h *hexImage) checksum() uint32 {
	var cs uint32
	for _, b := range h.data {
		cs += uint32(b)
	}

	return cs
}

// parseIntelHex reads an Intel HEX stream up to its end-of-file record and returns a
// contiguous hexImage. Supported record types: 00 (data), 01 (EOF), 02 (extended
// segment), 04 (extended linear address); 03 and 05 (start addresses) are ignored.
func parseIntelHex(r io.Reader) (*hexImage, error) {
	type segment struct {
		addr uint32
		data []byte
	}

	var (
		segments  []segment
		upperAddr uint32
	)

	scanner := bufio.NewScanner(r)

records:
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || line[0] != ':' {
			continue
		}

		raw, err := hex.DecodeString(line[1:])
		if err != nil {
			return nil, fmt.Errorf("invalid hex line %q: %w", line, err)
		}

		if len(raw) < 5 || len(raw) < 5+int(raw[0]) {
			return nil, fmt.Errorf("hex record too short: %q", line)
		}

		byteCount := int(raw[0])
		addr := uint32(binary.BigEndian.Uint16(raw[1:3]))
		recordType := raw[3]
		data := raw[4 : 4+byteCount]

		var sum byte
		for _, b := range raw[:4+byteCount] {
			sum += b
		}

		if raw[4+byteCount] != -sum {
			return nil, fmt.Errorf("checksum error in hex line %q", line)
		}

		switch recordType {
		case 0x00:
			segments = append(segments, segment{addr: upperAddr + addr, data: data})
		case 0x01:
			break records
		case 0x02:
			if len(data) < 2 {
				return nil, errors.New("extended segment record too short")
			}

			upperAddr = uint32(binary.BigEndian.Uint16(data)) << 4
		case 0x04:
			if len(data) < 2 {
				return nil, errors.New("extended linear address record too short")
			}

			upperAddr = uint32(binary.BigEndian.Uint16(data)) << 16
		case 0x03, 0x05:
		default:
			return nil, fmt.Errorf("unsupported HEX record type 0x%02X", recordType)
		}
	}

	if err := scanner.Err(); err != nil {
		return nil, err
	}

	if len(segments) == 0 {
		return nil, errors.New("no data records found in HEX file")
	}

	minAddr := segments[0].addr
	maxAddr := minAddr

	for _, seg := range segments {
		minAddr = min(minAddr, seg.addr)
		maxAddr = max(maxAddr, seg.addr+uint32(len(seg.data)))
	}

	imgData := make([]byte, maxAddr-minAddr)
	for _, seg := range segments {
		copy(imgData[seg.addr-minAddr:], seg.data)
	}

	return &hexImage{startAddr: minAddr, data: imgData}, nil
}
