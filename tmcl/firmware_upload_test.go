package tmcl

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

// hexRecord builds one Intel HEX line with a valid checksum.
func hexRecord(recordType byte, addr uint16, data ...byte) string {
	raw := append([]byte{byte(len(data)), byte(addr >> 8), byte(addr), recordType}, data...)

	var sum byte
	for _, b := range raw {
		sum += b
	}

	return ":" + strings.ToUpper(hex.EncodeToString(append(raw, -sum)))
}

func TestParseIntelHex(t *testing.T) {
	t.Parallel()

	src := strings.Join([]string{
		hexRecord(0x04, 0, 0x00, 0x01),
		hexRecord(0x00, 0x0010, 0x01, 0x02),
		hexRecord(0x00, 0x0014, 0x03),
		hexRecord(0x01, 0),
		hexRecord(0x00, 0x0020, 0xFF),
	}, "\n")

	img, err := parseIntelHex(strings.NewReader(src))
	if err != nil {
		t.Fatal(err)
	}

	if img.startAddr != 0x10010 {
		t.Errorf("startAddr = 0x%X, want 0x10010", img.startAddr)
	}

	// The gap at 0x10012-0x10013 is zero-filled; the record after EOF is ignored.
	if want := []byte{0x01, 0x02, 0x00, 0x00, 0x03}; !bytes.Equal(img.data, want) {
		t.Errorf("data = % X, want % X", img.data, want)
	}

	if got := img.checksum(); got != 6 {
		t.Errorf("checksum = %d, want 6", got)
	}
}

func TestParseIntelHexRejectsBrokenRecords(t *testing.T) {
	t.Parallel()

	valid := hexRecord(0x00, 0, 0xAA, 0xBB)

	cases := map[string]string{
		"truncated data": valid[:len(valid)-4],
		"bad checksum":   valid[:len(valid)-2] + "00",
		"no data":        hexRecord(0x01, 0),
	}

	for name, src := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if _, err := parseIntelHex(strings.NewReader(src)); err == nil {
				t.Error("want an error")
			}
		})
	}
}
