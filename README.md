# modem

Go package for driving a Hayes-compatible modem on a serial port: open and initialise the line, dial, answer, hang up, and get a `net.Conn` for the data phase of the call.

This is a library package — there is no CLI. It was written for FidoNet mailers and nodelist testers, which place and answer calls on real PSTN and GSM lines and then run a mailer session over the carrier, but nothing in it is specific to FidoNet: what runs on the connection is the caller's business.

It manages one modem. Sharing several lines between callers, deciding when a line goes out of service and reacting to configuration changes are left to the program using it.

## Features

- `Dial` and `Answer` with separate timeouts for the result code and for carrier, and a `DialResult` that keeps the raw `CONNECT` string, the parsed speed and protocol, and the timings
- `ModemConn`, a `net.Conn` over the carrier: read and write deadlines, a dropped DCD ends reads and writes with `ErrCarrierLost` instead of a stall, and `Abort` ends a transfer from another goroutine without hanging up under it
- Init sequences: a managed default per flow-control discipline, or the operator's own, one AT command per step, with a lint for sequences that break carrier or DTR handling
- Hang-up by DTR drop or by `+++ATH`, and a close-and-reopen fallback for lines that are a PTY in front of a TCP modem emulator
- `WaitForRing` for watching an idle line, reporting a dead port (`ErrPortUnreadable`) apart from a quiet one, with an optional sink for unsolicited result codes seen while waiting
- Post-call statistics capture (`PostCallStats`): a configured list of AT commands run after the call, their output kept as the modem sent it apart from line endings, including dumps that stop at a "press any key" pager — and recovery when a modem is left at that prompt
- Two command shapes GSM devices need: `SendATAwait` (result code now, the real answer later as an unsolicited line) and `SendATPrompt` (the `> ` prompt and Ctrl-Z of message submission), with extended `+CME ERROR` / `+CMS ERROR` results recognised
- `ForceClose` to break a blocked data-phase read or write from another goroutine, and a USB re-enumeration helper for a wedged USB modem (Linux)
- An optional byte-level wire trace that drops trace records under load rather than delaying the serial read loop

## Install

```
go get github.com/xx25/go-modem
```

## Usage

```go
package main

import (
	"fmt"
	"log"
	"time"

	"github.com/xx25/go-modem"
)

func main() {
	cfg := modem.DefaultConfig()
	cfg.Device = "/dev/ttyUSB0"

	m, err := modem.New(cfg)
	if err != nil {
		log.Fatal(err)
	}
	// Open opens the port and runs the init sequence.
	if err := m.Open(); err != nil {
		log.Fatal(err)
	}
	defer m.Close()

	// Up to 90 s for a result code, then up to 5 s for carrier.
	res, err := m.Dial("5551234", 90*time.Second, 5*time.Second)
	if err != nil {
		log.Fatal(err) // local failure: port not open, write failed
	}
	if !res.Success {
		log.Fatalf("no connection: %s", res.Error) // BUSY, NO CARRIER, ...
	}
	defer m.Hangup()

	fmt.Printf("%s after %s\n", res.ConnectString, res.DialTime)

	// A net.Conn over the carrier. Closing it does NOT hang up.
	conn := m.GetConn()
	if _, err := conn.Write([]byte("\r")); err != nil {
		log.Print(err)
	}
}
```

`Dial` and `Answer` return a non-nil `*DialResult` in every case. A call the modem refused (`BUSY`, `NO CARRIER`, `NO DIALTONE`, `NO ANSWER`) is a result with `Success == false` and a nil error. An error means there is no connection for another reason: the port is not open, the command could not be written, no result code came within the timeout, or `CONNECT` arrived and carrier (DCD) did not follow.

Whatever arrives behind the `CONNECT` line comes from the far side, not from the modem: a modem without error correction can deliver the other mailer's greeting in the same read. It is kept and returned by the first reads of `GetConn()`. A call placed or answered with `SendAT` does not go through this: there those bytes are part of the returned response.

After the last two the state of the line is not known — the modem may still be dialling, or connected. `Hangup` does nothing then, because the modem was never recorded as being in a call; use `Reset`, or `Close` and `Open`, before the next call.

`ModemConn.Close` is a no-op: the call ends with `Modem.Hangup`, which returns the modem to command mode ready for the next call. Statistics are not collected on hang-up; call `PostCallStats` after it.

### Deadlines

A timeout from `ModemConn` is a `net.Error` whose `Timeout()` is true. A read deadline may be set, or set in the past, from another goroutine while `Read` is blocked, and `Read` notices. A write deadline is taken when `Write` starts; changing it does not affect a `Write` already under way.

### Concurrency

A `Modem` is one line. Its methods take one lock, and `Dial`, `Answer` and `WaitForRing` hold it until they are done, so a `Close` or `Hangup` from another goroutine waits for them.

`ForceClose` closes the port without that lock. It ends a `ModemConn` read or write at once. It does **not** cut `Dial`, `Answer` or `WaitForRing` short: they treat the failing reads as silence and run to their own timeouts, so keep those timeouts as short as the line allows. After `ForceClose`, call `Close` before `Open`.

`ModemConn` reads and writes outside the lock, so that a transfer is not held up by it. Stop the transfer first — an expired deadline, or `Abort` — and only then call `Hangup` or `Close` from another goroutine.

## Configuration

`DefaultConfig` returns the values below; `New` applies the same defaults to any field left at zero, so a `Config` with only `Device` set is valid.

| Field | Meaning | Default |
|---|---|---|
| `Device` | Serial device path | required |
| `BaudRate` | DTE speed | 115200 |
| `FlowControl` | `FlowHardware` (RTS/CTS) or `FlowNone`. With `FlowNone` the port does no RTS/CTS, but a data-phase write still waits while the modem holds a readable CTS line low | hardware |
| `InitCommands` | Init sequence, one AT command per element | `DefaultInitSequence(FlowControl)` |
| `DialPrefix` | Dial command | `ATDT` |
| `HangupMethod` | `"dtr"` or `"escape"` (`+++ATH`) | `"dtr"` |
| `RequireDSR` | Refuse to dial or answer while DSR is low | false |
| `DialTimeout`, `CarrierTimeout` | Used by `DialNumber` | 200 s, 5 s |
| `ATCommandTimeout` | Wait for a command's result code | 5 s |
| `StatsCommands` | Commands `PostCallStats` runs; empty disables the capture | none |
| `Unsolicited` | Sink for unsolicited result codes seen by `WaitForRing` | none |
| `Debug`, `DebugWriter` | Log AT dialogues and control-line changes | off, stderr |
| `WireTrace`, `WireTraceWriter` | Dump every data byte. Starts a goroutine that is never stopped: for a modem that lives as long as the program | off |
| `Logger` | Structured warnings | `slog.Default()` |

`New` takes a copy of the `Config`; changing the struct afterwards has no effect, and to change a line's settings you close the modem and create a new one. The slices in it (`InitCommands`, `StatsCommands`) are not copied: do not modify them after `New`.

## Sentinel errors

| Error | Meaning |
|---|---|
| `ErrCarrierLost` | `ModemConn`: DCD dropped during the data phase |
| `ErrAborted` | `ModemConn`: `Abort` was called |
| `ErrPortUnreadable` | `WaitForRing`: every read in the window failed; the device is probably gone |
| `ErrBadATCommand` | `ValidateInitStep`: empty command, or one containing control characters |
| `ErrStatsResyncFailed` | The modem could not be brought back to command mode, after a statistics capture or an abandoned GSM prompt; do not reuse the line without reopening it |

All are matched with `errors.Is`.

## Platforms

Serial access comes from [github.com/xx25/go-serial](https://github.com/xx25/go-serial), the module's one dependency.

- **Linux** is where the package is used and tested, on USB and RS-232 modems and on PTYs in front of a TCP modem emulator.
- **Windows, FreeBSD, OpenBSD** build; they are not exercised by the tests.
- **macOS** builds with cgo only (the serial library reads its term settings through IOKit), so it does not cross-compile with `CGO_ENABLED=0`.
- `GetUSBDeviceID`, `ResetUSBDevice` and `Modem.USBReset` work on Linux only: they read `/sys/class/tty` and run `sudo usbreset`. On other systems they return an error.

## Security

- **AT commands are not sanitised for you.** `SendAT` writes what it is given. A command that comes from an operator or a stored setting should pass `ValidateInitStep` first, which refuses a command with a control character inside it, so one string cannot carry a second command.
- **Phone numbers go to the modem as typed**, after `FormatDialString` strips what is not a dial character. Decide who may dial what before calling `Dial`.
- **`ResetUSBDevice` runs `sudo usbreset`.** The process needs a sudoers rule for exactly that command; do not give it more.
- **A modem link is not authenticated or encrypted.** Whatever identifies the far end belongs to the session that runs on the connection.

## License

MIT — see [LICENSE](LICENSE).
