package modem

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// ptyModem is a modem behind a pseudo-terminal: it answers every command with
// OK and a dial or answer command with the scripted writes.
func ptyModem(t *testing.T, script []ptyWrite) string {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = master.Close() })
	var unlock, number uint32
	for request, argument := range map[uintptr]*uint32{
		syscall.TIOCSPTLCK: &unlock, syscall.TIOCGPTN: &number,
	} {
		if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), request,
			uintptr(unsafe.Pointer(argument))); errno != 0 {
			t.Skipf("pseudo-terminal: %v", errno)
		}
	}
	go func() {
		buf := make([]byte, 256)
		var line []byte
		for {
			n, err := master.Read(buf)
			if errors.Is(err, syscall.EIO) {
				// The other side is closed, perhaps to be reopened.
				time.Sleep(5 * time.Millisecond)
				continue
			}
			if err != nil {
				return
			}
			for _, b := range buf[:n] {
				if b != '\r' {
					line = append(line, b)
					continue
				}
				command := strings.ToUpper(string(line))
				line = nil
				if !strings.HasPrefix(command, "ATD") && command != "ATA" {
					_, _ = master.WriteString("\r\nOK\r\n")
					continue
				}
				for _, w := range script {
					time.Sleep(w.after)
					_, _ = master.WriteString(w.data)
				}
			}
		}
	}()
	return fmt.Sprintf("/dev/pts/%d", number)
}

type ptyWrite struct {
	after time.Duration
	data  string
}

func openPTYModem(t *testing.T, script []ptyWrite) *Modem {
	t.Helper()
	config := DefaultConfig()
	config.Device = ptyModem(t, script)
	config.InitCommands = []string{"ATZ", "ATE0"}
	config.HangupMethod = "escape"
	m, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Open(); err != nil {
		t.Skipf("no serial port over a pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

const tmailGreeting = "**EMSI_REQA77E\r\r[CONNECT 31200]\r\nT-Mail v.2608.NT/Noncommercial (C) 1992-99 by Andy Elkin\r\n**EMSI_REQA77E\r"

func TestPeerDataBehindConnectIsKept(t *testing.T) {
	const ms = time.Millisecond
	for _, c := range []struct {
		name   string
		script []ptyWrite
		line   string
		speed  int
		data   string
	}{
		// Our own soft modem towards 2:5005/82 on 2026-12-17, without error
		// correction: the report, the result and the greeting in one write.
		{"one write", []ptyWrite{{0, "\r\nModulation: V34\r\nProtocol: NONE\r\nTxRate: 31200\r\nCONNECT 28800\r\n" + tmailGreeting}},
			"CONNECT 28800", 28800, tmailGreeting},
		{"greeting later", []ptyWrite{{0, "\r\nCONNECT 28800\r\n"}, {100 * ms, tmailGreeting}},
			"CONNECT 28800", 28800, tmailGreeting},
		// Pieces further apart than one read of the port takes.
		{"line in pieces", []ptyWrite{{0, "\r\nCONN"}, {150 * ms, "ECT 2"}, {150 * ms, "8800/ARQ"}, {150 * ms, "\r"}, {10 * ms, "\n**EMSI"}, {0, "_REQA77E\r"}},
			"CONNECT 28800/ARQ", 28800, "**EMSI_REQA77E\r"},
		{"line feed never comes", []ptyWrite{{0, "\r\nCONNECT 9600\r"}, {200 * ms, "**EMSI_REQA77E\r"}},
			"CONNECT 9600", 9600, "**EMSI_REQA77E\r"},
		{"report before the result", []ptyWrite{{0, "\r\nLast result: DISCONNECT\r\nDISCONNECT\r\nCONNECTING 33600\r\n"}, {250 * ms, "CONNECT 9600\r\nHELLO"}},
			"CONNECT 9600", 9600, "HELLO"},
		{"other word in pieces", []ptyWrite{{0, "\r\nCONNECT"}, {150 * ms, "ING 33600\r\n"}, {150 * ms, "CONNECT 9600\r\nHELLO"}},
			"CONNECT 9600", 9600, "HELLO"},
		{"bare carriage return", []ptyWrite{{0, "\rCONNECT 9600\r**EMSI_REQA77E\r"}},
			"CONNECT 9600", 9600, "**EMSI_REQA77E\r"},
		{"silent peer", []ptyWrite{{0, "\r\nRING\r\nCONNECT 2400\r\n"}}, "CONNECT 2400", 2400, ""},
	} {
		for _, answer := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/answer=%v", c.name, answer), func(t *testing.T) {
				m := openPTYModem(t, c.script)
				var result *DialResult
				var err error
				if answer {
					result, err = m.Answer(0, 5*time.Second, time.Second)
				} else {
					result, err = m.Dial("5551212", 5*time.Second, time.Second)
				}
				if err != nil || !result.Success {
					t.Fatalf("result %+v, error %v", result, err)
				}
				if result.ConnectString != c.line || result.ConnectSpeed != c.speed {
					t.Errorf("got %q at %d, want %q at %d", result.ConnectString, result.ConnectSpeed, c.line, c.speed)
				}
				conn := m.GetConn()
				_ = conn.SetReadDeadline(time.Now().Add(400 * time.Millisecond))
				var got []byte
				// Small reads: held data must survive being taken piecemeal.
				for buf := make([]byte, 7); ; {
					n, err := conn.Read(buf)
					got = append(got, buf[:n]...)
					if err != nil {
						break
					}
				}
				if !bytes.Equal(got, []byte(c.data)) {
					t.Errorf("peer data %q, want %q", got, c.data)
				}
			})
		}
	}
}

// The modem's answer must reach the caller while the far side still waits for
// ours, not when a long read of the port runs out.
func TestConnectIsNoticedAtOnce(t *testing.T) {
	m := openPTYModem(t, []ptyWrite{{200 * time.Millisecond, "\r\nCONNECT 28800\r\n"}})
	result, err := m.Dial("5551212", 5*time.Second, time.Second)
	if err != nil || !result.Success {
		t.Fatalf("result %+v, error %v", result, err)
	}
	if result.DialTime > 800*time.Millisecond {
		t.Errorf("CONNECT sent after 200 ms was noticed after %v", result.DialTime)
	}
}

func TestEarlyDataDoesNotOutliveItsCall(t *testing.T) {
	m := openPTYModem(t, []ptyWrite{{0, "\r\nCONNECT 28800\r\nGREETING\r"}})
	if result, err := m.Dial("5551212", 5*time.Second, time.Second); err != nil || !result.Success {
		t.Fatalf("result %+v, error %v", result, err)
	}
	conn := m.GetConn()
	buf := make([]byte, 64)
	_ = conn.SetReadDeadline(time.Now().Add(-time.Second))
	if n, err := conn.Read(buf); n != 0 || err == nil {
		t.Errorf("a read past its deadline returned %q, %v", buf[:n], err)
	}
	if err := m.Hangup(); err != nil {
		t.Logf("hangup: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if n, _ := conn.Read(buf); bytes.Contains(buf[:n], []byte("GREETING")) {
		t.Errorf("%q of an ended call was delivered", buf[:n])
	}
}

func TestSplitConnect(t *testing.T) {
	for _, c := range []struct {
		response, line, rest string
		ended, lf            bool
	}{
		{"\r\nCONNECT 9600\r\nX", "\r\nCONNECT 9600\r\n", "X", true, false},
		{"CONNECT 9600\nX", "CONNECT 9600\n", "X", true, false},
		{"CONNECT 9600\rX", "CONNECT 9600\r", "X", true, false},
		{"CONNECT 9600\r", "CONNECT 9600\r", "", true, true},
		{"CONNECT 9600", "CONNECT 9600", "", false, false},
		{"CONNECT\r\n", "CONNECT\r\n", "", true, false},
		{"DISCONNECT\r\nX", "DISCONNECT\r\nX", "", false, false},
		{"DISCONNECT\r\n CONNECT 300\r\nX", "DISCONNECT\r\n CONNECT 300\r\n", "X", true, false},
		{"+COLP: CONNECTICUT\r\n", "+COLP: CONNECTICUT\r\n", "", false, false},
	} {
		line, rest, ended, lf := splitConnect([]byte(c.response))
		if string(line) != c.line || string(rest) != c.rest || ended != c.ended || lf != c.lf {
			t.Errorf("%q: got %q %q %v %v", c.response, line, rest, ended, lf)
		}
	}
}
