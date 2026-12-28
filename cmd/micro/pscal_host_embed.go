//go:build pscal_embed

package main

/*
#include <poll.h>
#include <stddef.h>
#include <stdint.h>
#include <stdlib.h>

// Text for the standard output of the task that runs this editor, which has it once the editor has ended.
__attribute__((weak)) void pscal_micro_output(const char *text, size_t length) { (void)text; (void)length; }

// The editor of this session works from now on: relative names are for its task's directory.
__attribute__((weak)) void pscal_micro_editor_bound(uint64_t session_id) { (void)session_id; }

static int pscal_wait_readable(int fd, int ms) {
	struct pollfd one = { .fd = fd, .events = POLLIN };
	return poll(&one, 1, ms);
}
*/
import "C"

import (
	"bytes"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"unsafe"

	"github.com/mattn/go-runewidth"
	"github.com/micro-editor/micro/v2/internal/action"
	"github.com/micro-editor/micro/v2/internal/config"
	"github.com/micro-editor/micro/v2/internal/screen"
	"github.com/micro-editor/micro/v2/internal/shell"
	"github.com/micro-editor/tcell/v2"
)

func init() {
	screen.HostAsk = pscalAsk
	shell.HostRun = pscalRun
	shell.HostCommand = pscalHere
	pscalNoteBound = func(rt *pscalRuntimeState) { C.pscal_micro_editor_bound(C.uint64_t(rt.sessionID)) }
}

// pscalWriteOutput gives text to the task that runs this editor. The tests have their own.
var pscalWriteOutput = func(text string) {
	if text == "" {
		return
	}
	ctext := C.CString(text)
	C.pscal_micro_output(ctext, C.size_t(len(text)))
	C.free(unsafe.Pointer(ctext))
}

// What is printed while an editor starts is for its task's output: -version and its like have nothing but
// that. There is one start at a time, that of whoever has pscalScreenBindMu.
type pscalStartOutput struct {
	stdout, stderr, w *os.File
	text              bytes.Buffer
	read              chan struct{}
}

var pscalStarting *pscalStartOutput

func pscalBeginStartOutput() {
	r, w, err := os.Pipe()
	if err != nil {
		return
	}
	s := &pscalStartOutput{stdout: os.Stdout, stderr: os.Stderr, w: w, read: make(chan struct{})}
	os.Stdout, os.Stderr = w, w
	go func() {
		_, _ = io.Copy(&s.text, r)
		_ = r.Close()
		close(s.read)
	}()
	pscalStarting = s
}

func pscalTakeStartOutput() string {
	s := pscalStarting
	if s == nil {
		return ""
	}
	pscalStarting = nil
	os.Stdout, os.Stderr = s.stdout, s.stderr
	_ = s.w.Close()
	<-s.read
	return s.text.String()
}

func pscalEndStartOutput() {
	pscalWriteOutput(pscalTakeStartOutput())
}

// pscalPrint is for the last words of an editor.
func pscalPrint(text string) {
	pscalEndStartOutput()
	pscalWriteOutput(text)
}

// pscalHangUp asks the editor of a session to leave, as SIGHUP does one that has a process of its own.
func pscalHangUp(sessionID uint64) bool {
	pscalRuntimeRegistryMu.Lock()
	rt := pscalRuntimeRegistry[sessionID]
	if rt == nil || rt.hangup == nil {
		pscalRuntimeRegistryMu.Unlock()
		return false
	}
	if !pscalHungUp(rt) {
		close(rt.hangup)
	}
	scr := rt.screen
	pscalRuntimeRegistryMu.Unlock()
	if scr != nil {
		// It may be waiting for the screen alone.
		_ = scr.PostEvent(tcell.NewEventResize(scr.Size()))
	}
	return true
}

//export pscal_micro_go_hang_up
func pscal_micro_go_hang_up(sessionID C.uint64_t) C.int {
	if pscalHangUp(uint64(sessionID)) {
		return C.int(1)
	}
	return C.int(0)
}

// pscalAway lets the other editors go on while this one waits, and has its state back afterwards.
func pscalAway(rt *pscalRuntimeState, wait func()) {
	action.ResetKeyEvents()
	pscalCaptureRuntimeStateLocked(rt)
	pscalScreenBindMu.Unlock()
	defer func() {
		pscalScreenBindMu.Lock()
		pscalBindRuntimeStateLocked(rt)
	}()
	wait()
}

// pscalAsk shows text on the terminal of the editor that is bound and gives the line typed there. When it
// is to leave instead, with Ctrl-c or since the host said so, it does, from here.
func pscalAsk(text string) (string, bool) {
	rt := pscalBound
	if rt == nil {
		return "", false
	}
	if rt.leaving {
		pscalPrint(text + "\n")
		return "", false
	}
	if rt.screen == nil && (rt.tcellInFD < 0 || rt.tcellOutFD < 0) {
		pscalPrint(text + "\n")
		exitWithRuntime(rt, 1)
	}
	starting := pscalStarting != nil
	text = pscalTakeStartOutput() + text
	var answer string
	answered := false
	pscalAway(rt, func() {
		// The key in whose action this asks has been taken, and those of the answer come next.
		pscalNoteInput(pscalInputReady, rt)
		if rt.screen == nil {
			answer, answered = pscalAskOnLine(rt, text)
		} else {
			answer, answered = pscalAskOnScreen(rt, text)
		}
	})
	if starting {
		pscalBeginStartOutput()
	}
	if !answered {
		exitWithRuntime(rt, 130)
	}
	return answer, true
}

// pscalAskOnScreen asks where the editor's text is. The key that ends the answer stays begun, so that the
// next is taken only once the editor goes on.
func pscalAskOnScreen(rt *pscalRuntimeState, text string) (string, bool) {
	var answer []rune
	// A new size that came meanwhile is the editor's too: its panes have none before the first.
	defer func() { _ = rt.screen.PostEvent(tcell.NewEventResize(rt.screen.Size())) }()
	for {
		pscalShowText(rt.screen, text+string(answer))
		pscalNoteInput(pscalInputFinished, rt)
		if pscalHungUp(rt) {
			return "", false
		}
		var event tcell.Event
		if rt.events == nil {
			event = rt.screen.PollEvent()
		} else {
			select {
			case event = <-rt.events:
			case <-rt.hangup:
			}
		}
		if event == nil || pscalHungUp(rt) {
			return "", false
		}
		key, isKey := event.(*tcell.EventKey)
		if !isKey {
			continue
		}
		pscalNoteInput(pscalInputBegun, rt)
		switch key.Key() {
		case tcell.KeyEnter, tcell.KeyCtrlJ: // Return, as either is what a terminal here sends
			return string(answer), true
		case tcell.KeyCtrlC:
			return "", false
		case tcell.KeyBackspace, tcell.KeyBackspace2:
			if len(answer) > 0 {
				answer = answer[:len(answer)-1]
			}
		case tcell.KeyRune:
			answer = append(answer, key.Rune())
		}
	}
}

// pscalShowText puts text on the whole screen, its end if it has more lines than that.
func pscalShowText(scr tcell.Screen, text string) {
	width, height := scr.Size()
	lines := pscalWrap(text, width)
	if len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	scr.Fill(' ', config.DefStyle)
	x := 0
	for y, line := range lines {
		x = 0
		for _, r := range line {
			scr.SetContent(x, y, r, nil, config.DefStyle)
			x += runewidth.RuneWidth(r)
		}
	}
	scr.ShowCursor(x, len(lines)-1)
	scr.Show()
}

// pscalWrap breaks text into lines of at most width columns, between words where it can.
func pscalWrap(text string, width int) []string {
	if width < 1 {
		width = 1
	}
	var lines []string
	for _, line := range strings.Split(strings.ReplaceAll(text, "\t", "    "), "\n") {
		for runewidth.StringWidth(line) > width {
			cut, columns, space := 0, 0, 0
			for i, r := range line {
				columns += runewidth.RuneWidth(r)
				if columns > width && i > 0 {
					break
				}
				cut = i + len(string(r))
				if r == ' ' {
					space = cut
				}
			}
			if space > 0 {
				cut = space
			}
			lines = append(lines, line[:cut])
			line = line[cut:]
		}
		lines = append(lines, line)
	}
	return lines
}

// pscalAskOnLine asks before there is a screen. The terminal is raw then, and a read gives one key.
func pscalAskOnLine(rt *pscalRuntimeState, text string) (string, bool) {
	say := func(s string) {
		_, _ = syscall.Write(rt.tcellOutFD, []byte(strings.ReplaceAll(s, "\n", "\r\n")))
	}
	say(text)
	var answer []byte
	key := make([]byte, 64)
	for {
		pscalNoteInput(pscalInputFinished, rt)
		for C.pscal_wait_readable(C.int(rt.tcellInFD), 50) <= 0 {
			if pscalHungUp(rt) {
				return "", false
			}
		}
		n, err := syscall.Read(rt.tcellInFD, key)
		if err == syscall.EINTR {
			continue
		}
		if n <= 0 || pscalHungUp(rt) {
			return "", false
		}
		pscalNoteInput(pscalInputBegun, rt)
		for _, c := range key[:n] {
			if c == 27 {
				break // an arrow, or another key that sends more than itself
			}
			switch {
			case c == '\r' || c == '\n':
				say("\n")
				return string(answer), true
			case c == 3:
				say("\n")
				return "", false
			case c == 8 || c == 127:
				if len(answer) > 0 {
					answer = answer[:len(answer)-1]
					say("\b \b")
				}
			case c >= ' ' && c < 127:
				answer = append(answer, c)
				say(string(rune(c)))
			}
		}
	}
}

// pscalHere makes a command run in the directory of the editor that is bound. Its process would have the
// host's, and the chdir that Go would do for Dir is the editor's own as well.
func pscalHere(cmd *exec.Cmd) {
	dir, err := os.Getwd()
	if err != nil || cmd.Err != nil {
		return
	}
	cmd.Args = append([]string{"sh", "-c", `cd "$1" && shift && exec "$@"`, "sh", dir, cmd.Path}, cmd.Args[1:]...)
	cmd.Path = "/bin/sh"
}

// pscalRun runs a command in a group of its own and gives what it printed. Ctrl-c ends it.
func pscalRun(input string, cmd *exec.Cmd) (string, error) {
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		return "", err
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	kill := func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	rt := pscalBound
	if rt == nil || rt.screen == nil || rt.events == nil {
		err := <-ended
		return out.String(), err
	}
	var err error
	pscalAway(rt, func() {
		for {
			pscalShowText(rt.screen, "Running "+input+"\n\nCtrl-c ends it.")
			pscalNoteInput(pscalInputFinished, rt)
			select {
			case err = <-ended:
				return
			case <-rt.hangup:
				kill()
				err = <-ended
				return
			case event := <-rt.events:
				if key, isKey := event.(*tcell.EventKey); isKey {
					pscalNoteInput(pscalInputBegun, rt)
					if key.Key() == tcell.KeyCtrlC {
						kill()
					}
				}
			}
		}
	})
	return out.String(), err
}
