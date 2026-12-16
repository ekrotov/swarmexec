// Copyright 2026 Cloud Surfers GmbH
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/hinshun/vt10x"
	"github.com/rivo/tview"

	"swarmshell/client/internal/agentcall"
	"swarmshell/client/internal/resolve"
	"swarmshell/client/internal/session"
	pb "swarmshell/internal/pb"
)

// terminalView is a tview primitive that embeds a vt10x terminal emulator and
// bridges it to an agent Exec stream: the exec output is fed into the emulator
// and rendered into the pane, key events are encoded and sent to the exec
// stdin, and pane resizes are forwarded to the remote TTY.
type terminalView struct {
	*tview.Box
	app *tview.Application
	vt  vt10x.Terminal

	mu         sync.Mutex
	cols, rows int

	// keys is the only way input reaches the session. The UI goroutine (key
	// events) and the emulator's reply writer (which runs under the emulator
	// lock) only ever enqueue, never block; one writer goroutine started by
	// run drains it into the exec stdin pipe. A blocking write from either
	// would freeze the UI whenever the session is not (yet, or any more)
	// reading: during the dial, after a failed dial, after the shell exited.
	keys chan []byte

	// dial opens the agent connection; nil means agentcall's (a seam for tests).
	dial func(ctx context.Context, host string) (*agentcall.Conn, error)

	resizeCh chan os.Signal
	detach   func()      // close the modal (set by the caller)
	ended    atomic.Bool // session finished; any key now closes the modal
}

// showEnded freezes the pane with the session output still visible, appends a
// closing hint, and switches to "any key closes" mode (used when the command
// failed so the operator can read the error before the modal disappears).
func (v *terminalView) showEnded(msg string) {
	_, _ = v.vt.Write([]byte("\r\n" + msg + "\r\n"))
	v.ended.Store(true)
}

func newTerminalView(app *tview.Application) *terminalView {
	v := &terminalView{
		Box:      tview.NewBox(),
		app:      app,
		cols:     80,
		rows:     24,
		resizeCh: make(chan os.Signal, 1),
		keys:     make(chan []byte, inputQueueSize),
	}
	v.Box.SetBorder(true)
	// The emulator's reply writer (cursor-position reports etc.) goes to stdin.
	v.vt = vt10x.New(vt10x.WithSize(v.cols, v.rows), vt10x.WithWriter(replyWriter{v}))
	return v
}

// inputQueueSize is how many pending input chunks the pane holds before it
// drops further keys (a stalled session must not stall the UI).
const inputQueueSize = 256

// sendInput queues b for the session without ever blocking; when the queue is
// full the input is dropped.
func (v *terminalView) sendInput(b []byte) {
	select {
	case v.keys <- b:
	default:
	}
}

// pumpInput is the single writer to the exec stdin pipe: it drains keys until
// ctx ends or the pipe is closed, then closes the pipe.
func (v *terminalView) pumpInput(ctx context.Context, pw *io.PipeWriter) {
	defer pw.Close()
	// A Write blocked on a pipe nobody reads yet cannot see ctx; closing the
	// pipe is what wakes it.
	defer context.AfterFunc(ctx, func() { _ = pw.Close() })()
	for {
		select {
		case b := <-v.keys:
			if _, err := pw.Write(b); err != nil {
				return
			}
		case <-ctx.Done():
			return
		}
	}
}

// terminalSession is what one exec session in the pane runs: the container,
// the command, whether it gets a TTY, and the user to run it as ("" for the
// image's default).
type terminalSession struct {
	ep      resolve.Endpoint
	command []string
	tty     bool
	user    string
}

// run dials the agent and runs the exec session, feeding output into the
// emulator. onDone is invoked (off the UI goroutine) when the session ends.
func (v *terminalView) run(ctx context.Context, ac *agentcall.Client, s terminalSession, connectTimeout time.Duration, onDone func(int, error)) {
	pr, pw := io.Pipe()
	v.mu.Lock()
	cols, rows := v.cols, v.rows
	v.mu.Unlock()

	go func() {
		// Keys typed before the session is up wait in the queue (or in the
		// pipe writer, on this goroutine's side); they never reach the UI loop.
		ictx, icancel := context.WithCancel(ctx)
		go v.pumpInput(ictx, pw)
		// fail ends input and unblocks a writer stuck on the pipe BEFORE
		// onDone runs, so nothing is left waiting for a reader that is gone.
		fail := func(code int, err error) {
			icancel()
			_ = pr.CloseWithError(err)
			onDone(code, err)
		}
		dctx, dcancel := context.WithTimeout(ctx, connectTimeout)
		dial := v.dial
		if dial == nil {
			dial = ac.Conn
		}
		conn, err := dial(dctx, s.ep.DialHost)
		dcancel()
		if err != nil {
			fail(session.TransportFailure, err)
			return
		}
		defer conn.Close()

		stream, err := conn.Agent().Exec(ctx)
		if err != nil {
			fail(session.TransportFailure, fmt.Errorf("open exec stream: %w", err))
			return
		}

		code, runErr := session.Run(ctx, stream, session.Options{
			Start: &pb.StartExec{
				ContainerId: s.ep.ContainerID,
				Cmd:         s.command,
				Tty:         s.tty,
				Width:       uint32(cols),
				Height:      uint32(rows),
				User:        s.user,
			},
			Stdin:        pr,
			Stdout:       vtSink{v},
			Stderr:       vtSink{v},
			ResizeEvents: v.resizeCh,
			SizeFn:       v.size,
		})
		icancel()
		_ = pr.Close()
		onDone(code, runErr)
	}()
}

func (v *terminalView) size() (uint32, uint32, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return uint32(v.cols), uint32(v.rows), nil
}

// Draw renders the emulator's screen into the pane, resizing the emulator (and
// the remote TTY) when the pane geometry changes.
func (v *terminalView) Draw(screen tcell.Screen) {
	v.Box.DrawForSubclass(screen, v)
	x, y, w, h := v.GetInnerRect()
	if w <= 0 || h <= 0 {
		return
	}

	// Only decide under v.mu; Resize takes the emulator lock, which vt.Write
	// holds while its reply writer wants v.mu — taking them in that order
	// here would be the inverse of the parse path.
	v.mu.Lock()
	changed := w != v.cols || h != v.rows
	if changed {
		v.cols, v.rows = w, h
	}
	v.mu.Unlock()
	if changed {
		v.vt.Resize(w, h)
		select {
		case v.resizeCh <- resizeSignal{}:
		default:
		}
	}

	v.vt.Lock()
	defer v.vt.Unlock()
	cols, rows := v.vt.Size()
	cur := v.vt.Cursor()
	curVisible := v.vt.CursorVisible()
	for row := 0; row < h && row < rows; row++ {
		for col := 0; col < w && col < cols; col++ {
			g := v.vt.Cell(col, row)
			ch := g.Char
			if ch == 0 {
				ch = ' '
			}
			st := tcell.StyleDefault.
				Foreground(vtColor(g.FG)).
				Background(vtColor(g.BG))
			if curVisible && col == cur.X && row == cur.Y {
				st = st.Reverse(true)
			}
			screen.SetContent(x+col, y+row, ch, nil, st)
		}
	}
}

// InputHandler encodes key events into terminal input bytes and writes them to
// the input queue. Ctrl-] detaches (closes the modal) without ending the shell.
func (v *terminalView) InputHandler() func(event *tcell.EventKey, setFocus func(p tview.Primitive)) {
	return v.WrapInputHandler(func(ev *tcell.EventKey, _ func(tview.Primitive)) {
		// After the session ended (e.g. the command failed), the pane is frozen
		// with the output visible; any key closes it.
		if v.ended.Load() {
			if v.detach != nil {
				v.detach()
			}
			return
		}
		if ev.Key() == tcell.KeyCtrlRightSq { // Ctrl-]
			if v.detach != nil {
				v.detach()
			}
			return
		}
		if b := encodeKey(ev); b != nil {
			v.sendInput(b)
		}
	})
}

// resizeSignal is a cross-platform os.Signal placeholder pushed onto the resize
// channel (session.pumpResize ignores the value and just re-reads the size).
// Avoids syscall.SIGWINCH, which does not exist on Windows.
type resizeSignal struct{}

func (resizeSignal) String() string { return "resize" }
func (resizeSignal) Signal()        {}

// vtSink feeds exec output into the emulator and requests a redraw.
type vtSink struct{ v *terminalView }

func (s vtSink) Write(p []byte) (int, error) {
	_, _ = s.v.vt.Write(p)
	s.v.app.QueueUpdateDraw(func() {})
	return len(p), nil
}

// replyWriter forwards emulator replies to the exec stdin.
type replyWriter struct{ v *terminalView }

func (r replyWriter) Write(p []byte) (int, error) {
	// Called under the emulator lock: must not block, and p is reused.
	r.v.sendInput(append([]byte(nil), p...))
	return len(p), nil
}

// vtColor maps a vt10x color to a tcell color (default, 256-palette, or 24-bit).
func vtColor(c vt10x.Color) tcell.Color {
	switch {
	case c == vt10x.DefaultFG || c == vt10x.DefaultBG:
		return tcell.ColorDefault
	case c < 256:
		return tcell.PaletteColor(int(c))
	case c < (1 << 24):
		return tcell.NewRGBColor(int32((c>>16)&0xff), int32((c>>8)&0xff), int32(c&0xff))
	}
	return tcell.ColorDefault
}

// ctrlCCapture decides what happens to a Ctrl-C key event, given the currently
// focused primitive. It exists because tview's Application has ONE hard-coded
// global key: Ctrl-C stops the app (application.go, "if event == originalEvent
// && KeyCtrlC { Stop() }"), and that check runs BEFORE the event reaches any
// primitive. So without an app-level input capture, Ctrl-C inside a container
// shell would kill the whole TUI instead of interrupting the remote process.
//
//   - Shell focused (*terminalView): return a FRESH Ctrl-C event. Because it is
//     no longer the original event pointer, tview skips its Stop() and delivers
//     it down to the terminal view, which encodes it as ^C (0x03) into the
//     remote PTY — so `tail -f` etc. get SIGINT, as in a normal terminal.
//   - Anywhere else: return nil to SWALLOW it. Quitting is on the `q` key; a
//     stray Ctrl-C must not tear down the whole session by accident.
//   - Not Ctrl-C: pass through unchanged.
func ctrlCCapture(ev *tcell.EventKey, focused tview.Primitive) *tcell.EventKey {
	if ev.Key() != tcell.KeyCtrlC {
		return ev
	}
	if _, ok := focused.(*terminalView); ok {
		return tcell.NewEventKey(tcell.KeyCtrlC, 0, tcell.ModNone)
	}
	return nil
}

// encodeKey turns a tcell key event into the bytes a terminal would send.
func encodeKey(ev *tcell.EventKey) []byte {
	if ev.Key() == tcell.KeyRune {
		if ev.Modifiers()&tcell.ModCtrl != 0 {
			return []byte{byte(ev.Rune()) & 0x1f}
		}
		r := []byte(string(ev.Rune()))
		if ev.Modifiers()&tcell.ModAlt != 0 {
			return append([]byte{0x1b}, r...)
		}
		return r
	}
	// The named keys come first: Enter, Tab, Esc and Backspace share their
	// codes with Ctrl-M, Ctrl-I, Ctrl-[ and Ctrl-H.
	if seq, ok := keySequences[ev.Key()]; ok {
		return []byte(seq)
	}
	// Control combinations: tcell maps Ctrl-A..Ctrl-_ to a contiguous range of
	// key codes; the control byte is the offset from KeyCtrlA plus one (^A = 1).
	if k := ev.Key(); k >= tcell.KeyCtrlA && k <= tcell.KeyCtrlUnderscore {
		return []byte{byte(k-tcell.KeyCtrlA) + 1}
	}
	return nil
}

// keySequences is what a terminal sends for each named key.
var keySequences = map[tcell.Key]string{
	tcell.KeyEnter:      "\r",
	tcell.KeyTab:        "\t",
	tcell.KeyBacktab:    "\x1b[Z",
	tcell.KeyEsc:        "\x1b",
	tcell.KeyBackspace:  "\x7f",
	tcell.KeyBackspace2: "\x7f",
	tcell.KeyDelete:     "\x1b[3~",
	tcell.KeyInsert:     "\x1b[2~",
	tcell.KeyUp:         "\x1b[A",
	tcell.KeyDown:       "\x1b[B",
	tcell.KeyRight:      "\x1b[C",
	tcell.KeyLeft:       "\x1b[D",
	tcell.KeyHome:       "\x1b[H",
	tcell.KeyEnd:        "\x1b[F",
	tcell.KeyPgUp:       "\x1b[5~",
	tcell.KeyPgDn:       "\x1b[6~",
}
