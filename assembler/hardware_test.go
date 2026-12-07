//go:build hardware

// To run this test you need a TMCM-351 (or compatible) board attached to a
// serial port.  Normal "go test ./assembler/" will never compile this file.
// Run it explicitly with:
//
//	go test -tags hardware -v -run TestCSUBDepthHardware ./assembler/
//
// The serial port defaults to /dev/ttyACM0; override with the TMCL_PORT env var:
//
//	TMCL_PORT=/dev/ttyUSB0 go test -tags hardware -v -run TestCSUBDepthHardware ./assembler/

package assembler_test

import (
	"os"
	"testing"
	"time"

	"github.com/raceresult/go-tmcl/v3/assembler"
	"github.com/raceresult/go-tmcl/v3/tmcl"
)

// globalParamBank is the TMCM-351 user-variable bank used as a scratchpad.
const globalParamBank = 2

func TestCSUBDepthHardware(t *testing.T) {
	port := os.Getenv("TMCL_PORT")
	if port == "" {
		port = "/dev/ttyACM0"
	}

	board := tmcl.NewSerial()
	if err := board.OpenPort(port, 9600); err != nil {
		t.Skipf("cannot open %s (board not connected?): %v", port, err)
	}
	defer board.ClosePort()

	ver, err := board.GetFirmwareVersion()
	if err != nil {
		t.Skipf("board not responding on %s: %v", port, err)
	}
	t.Logf("board firmware: %s", ver)

	// flashAndProbe compiles sourcePath (bypassing the call-depth check so that
	// the depth-9 program is not rejected by the assembler), flashes it to the
	// board, runs it, waits for it to stop, and then reads back global user
	// parameter 0 in bank 2 as the sentinel value.
	flashAndProbe := func(t *testing.T, sourcePath string) int32 {
		t.Helper()

		opts := assembler.Options{
			AppendStop:     true,
			CheckCallDepth: false, // intentionally bypassed — we want to test the hardware
		}
		instructions, err := assembler.CompileFileOpts(sourcePath, opts)
		if err != nil {
			t.Fatalf("compile %s: %v", sourcePath, err)
		}
		t.Logf("compiled %d instructions", len(instructions))

		if err := board.StopMotors(3); err != nil {
			t.Fatalf("stop motors: %v", err)
		}
		if err := board.DownloadProgram(instructions); err != nil {
			t.Fatalf("download program: %v", err)
		}
		if err := board.RunProgram(); err != nil {
			t.Fatalf("run program: %v", err)
		}

		// Poll until the program stops (or we time out).
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			status, err := board.GetApplicationStatus()
			if err != nil {
				t.Fatalf("get application status: %v", err)
			}
			if status == tmcl.ApplicationStopped {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		// Check the program actually stopped.
		status, err := board.GetApplicationStatus()
		if err != nil {
			t.Fatalf("get application status: %v", err)
		}
		if status != tmcl.ApplicationStopped {
			t.Logf("WARNING: program did not stop within 5 s (status=%v) — board may have hung", status)
		}

		// Read back the sentinel written by the innermost subroutine.
		sentinel, err := board.GGP(0, globalParamBank)
		if err != nil {
			t.Fatalf("GGP 0,%d: %v", globalParamBank, err)
		}
		return sentinel
	}

	t.Run("depth8", func(t *testing.T) {
		sentinel := flashAndProbe(t, "testdata/csub-depth8.tmc")
		t.Logf("GGP(0,%d) after depth-8 run = %d", globalParamBank, sentinel)
		if sentinel != 255 {
			t.Errorf("depth-8: expected sentinel 255 (innermost sub ran), got %d", sentinel)
		} else {
			t.Logf("PASS: innermost subroutine at depth 8 ran successfully")
		}
	})

	t.Run("depth9", func(t *testing.T) {
		sentinel := flashAndProbe(t, "testdata/csub-depth9.tmc")
		t.Logf("GGP(0,%d) after depth-9 run = %d", globalParamBank, sentinel)
		// Verified on firmware 015F0430: the 9th CSUB is silently treated as a
		// no-op — the call stack is full so the instruction is skipped, execution
		// continues with the RSUB that follows the CSUB in sub8, and the program
		// returns normally.  There is no error flag, no exception, no indication
		// at runtime that the call was dropped.  This is exactly why the
		// assembler-level checkCSUBDepth check exists.
		if sentinel != 0 {
			t.Errorf("depth-9: expected sentinel 0 (sub9 silently skipped), got %d", sentinel)
		} else {
			t.Logf("PASS: 9th CSUB was silently skipped — sentinel remained 0 (sub9 never ran)")
		}
	})
}

