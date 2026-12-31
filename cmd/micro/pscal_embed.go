//go:build pscal_embed

package main

/*
#include <stdint.h>

__attribute__((weak))
uint64_t pscal_micro_current_session_id(void) {
	return 0;
}

__attribute__((weak))
int pscal_micro_current_stdio_fds(int *stdin_fd, int *stdout_fd) {
	if (stdin_fd) {
		*stdin_fd = -1;
	}
	if (stdout_fd) {
		*stdout_fd = -1;
	}
	return 0;
}

// How far the event loop is with a session's input, for the host that passes it on: running, a key
// taken up, done with it, and no more wanted.
__attribute__((weak)) void pscal_micro_input_ready(uint64_t session_id) { (void)session_id; }
__attribute__((weak)) void pscal_micro_input_begun(uint64_t session_id) { (void)session_id; }
__attribute__((weak)) void pscal_micro_input_finished(uint64_t session_id) { (void)session_id; }
__attribute__((weak)) void pscal_micro_input_closed(uint64_t session_id) { (void)session_id; }
*/
import "C"

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"unsafe"

	"github.com/micro-editor/tcell/v2"
)

var pscalRuntimeRegistry = map[uint64]*pscalRuntimeState{}

func pscalSessionIDFromHost() uint64 {
	return uint64(C.pscal_micro_current_session_id())
}

func pscalCurrentStdioFDsFromHost() (int, int, bool) {
	var stdinFD C.int
	var stdoutFD C.int
	if C.pscal_micro_current_stdio_fds(&stdinFD, &stdoutFD) == 0 {
		return 0, 0, false
	}
	if stdinFD < 0 || stdoutFD < 0 {
		return 0, 0, false
	}
	return int(stdinFD), int(stdoutFD), true
}

func init() {
	pscalInputReady = func(rt *pscalRuntimeState) { C.pscal_micro_input_ready(C.uint64_t(rt.sessionID)) }
	pscalInputBegun = func(rt *pscalRuntimeState) { C.pscal_micro_input_begun(C.uint64_t(rt.sessionID)) }
	pscalInputFinished = func(rt *pscalRuntimeState) { C.pscal_micro_input_finished(C.uint64_t(rt.sessionID)) }
	pscalInputClosed = func(rt *pscalRuntimeState) { C.pscal_micro_input_closed(C.uint64_t(rt.sessionID)) }
}

// pscalLaunchContext says for which session an editor starts, and on which descriptors. The tests have
// their own.
var pscalLaunchContext = pscalPopulateRuntimeLaunchContext

func pscalPopulateRuntimeLaunchContext(rt *pscalRuntimeState) {
	if rt == nil {
		return
	}
	if sessionID := pscalSessionIDFromHost(); sessionID != 0 {
		rt.sessionID = sessionID
	} else {
		rt.sessionID = pscalSessionIDFromEnv()
	}
	if stdinFD, stdoutFD, ok := pscalCurrentStdioFDsFromHost(); ok {
		rt.tcellInFD = stdinFD
		rt.tcellOutFD = stdoutFD
	} else {
		rt.tcellInFD = -1
		rt.tcellOutFD = -1
	}
}

func pscalSessionIDFromEnv() uint64 {
	value := strings.TrimSpace(os.Getenv("PSCAL_MICRO_SESSION_ID"))
	if value == "" {
		return 0
	}
	id, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0
	}
	return id
}

func pscalRegisterRuntime(rt *pscalRuntimeState) {
	if rt == nil || rt.sessionID == 0 {
		return
	}
	pscalRuntimeRegistryMu.Lock()
	pscalRuntimeRegistry[rt.sessionID] = rt
	pscalRuntimeRegistryMu.Unlock()
}

func pscalUnregisterRuntime(rt *pscalRuntimeState) {
	if rt == nil || rt.sessionID == 0 {
		return
	}
	pscalRuntimeRegistryMu.Lock()
	current, ok := pscalRuntimeRegistry[rt.sessionID]
	if ok && current == rt {
		delete(pscalRuntimeRegistry, rt.sessionID)
	}
	pscalRuntimeRegistryMu.Unlock()
}

func pscalPostRuntimeResize(sessionID uint64, cols, rows int) bool {
	if sessionID == 0 || cols <= 0 || rows <= 0 {
		return false
	}
	pscalRuntimeRegistryMu.Lock()
	rt := pscalRuntimeRegistry[sessionID]
	var scr tcell.Screen
	if rt != nil {
		scr = rt.screen
	}
	pscalRuntimeRegistryMu.Unlock()
	if scr == nil {
		return false
	}
	rt.lastResizeCols = cols
	rt.lastResizeRows = rows
	defer func() {
		_ = recover()
	}()
	if applier, ok := scr.(interface{ PSCALApplyResize(int, int) }); ok {
		applier.PSCALApplyResize(cols, rows)
		return true
	}
	return scr.PostEvent(tcell.NewEventResize(cols, rows)) == nil
}

func pscalHasConfigDirFlag(args []string) bool {
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if arg == "-config-dir" {
			return true
		}
		if strings.HasPrefix(arg, "-config-dir=") {
			return true
		}
	}
	return false
}

// pscalResolveWorkdir is the home that the host's shell has. The host names the folder for the settings in it as the
// first -config-dir. Go's own copy of the environment is from the start of the process, and has the user's real home.
func pscalResolveWorkdir(args []string) string {
	for i := 1; i+1 < len(args); i++ {
		if args[i] != "-config-dir" {
			continue
		}
		if home := strings.TrimSuffix(args[i+1], "/.config/micro"); home != args[i+1] && home != "" {
			return home
		}
		break
	}
	workdir := os.Getenv("PSCALI_WORKDIR")
	if workdir != "" {
		return workdir
	}
	containerRoot := os.Getenv("PSCALI_CONTAINER_ROOT")
	if containerRoot != "" {
		return filepath.Join(containerRoot, "Documents", "home")
	}
	home := os.Getenv("HOME")
	if home != "" {
		return home
	}
	return ""
}

func pscalPrepareConfigEnv(args []string) (configDir string) {
	workdir := pscalResolveWorkdir(args)
	if workdir == "" {
		return ""
	}
	xdgHome := filepath.Join(workdir, ".config")
	configDir = filepath.Join(xdgHome, "micro")
	pscalSetenv("PSCALI_WORKDIR", workdir)
	pscalSetenv("HOME", workdir)
	pscalSetenv("XDG_CONFIG_HOME", xdgHome)
	pscalSetenv("MICRO_CONFIG_HOME", configDir)
	_ = os.MkdirAll(configDir, 0o700)
	return configDir
}

func pscalInjectConfigDir(args []string, configDir string) []string {
	if len(args) == 0 || pscalHasConfigDirFlag(args) || configDir == "" {
		return args
	}
	patched := make([]string, 0, len(args)+2)
	patched = append(patched, args[0], "-config-dir", configDir)
	patched = append(patched, args[1:]...)
	return patched
}

func pscalRunEmbedded(args []string) (status int) {
	configDir := pscalPrepareConfigEnv(args)
	if configDir == "" {
		fmt.Fprintln(os.Stderr, "micro: warning: unable to resolve writable config directory")
	}
	// Never taken back: the terminal library asks for it too, and another editor may still run.
	_ = os.Setenv("PSCAL_MICRO_EMBEDDED", "1")
	rt := &pscalRuntimeState{
		embeddedMode: true,
		args:         pscalInjectConfigDir(args, configDir),
		hangup:       make(chan struct{}),
	}
	pscalLaunchContext(rt)
	pscalRegisterRuntime(rt)
	defer pscalUnregisterRuntime(rt)

	defer func() {
		if r := recover(); r != nil {
			if code, ok := pscalExitCodeFromRecovered(r); ok {
				status = code
				return
			}
			pscalWriteOutput(fmt.Sprintf("micro: internal panic: %v\nmicro: panic stack:\n%s\n", r, debug.Stack()))
			status = 1
		}
	}()

	pscalMicroMain(rt)
	return status
}

func pscalArgvToStrings(argc C.int, argv **C.char) []string {
	count := int(argc)
	if count <= 0 {
		return []string{"micro"}
	}
	args := make([]string, 0, count)
	base := uintptr(unsafe.Pointer(argv))
	step := unsafe.Sizeof(*argv)
	for i := 0; i < count; i++ {
		ptr := *(**C.char)(unsafe.Pointer(base + uintptr(i)*step))
		if ptr == nil {
			break
		}
		args = append(args, C.GoString(ptr))
	}
	if len(args) == 0 {
		args = append(args, "micro")
	}
	return args
}

//export pscal_micro_go_main_entry
func pscal_micro_go_main_entry(argc C.int, argv **C.char) C.int {
	args := pscalArgvToStrings(argc, argv)
	status := pscalRunEmbedded(args)
	return C.int(status)
}

//export pscal_micro_go_notify_resize
func pscal_micro_go_notify_resize(sessionID C.uint64_t, cols C.int, rows C.int) C.int {
	if pscalPostRuntimeResize(uint64(sessionID), int(cols), int(rows)) {
		return C.int(1)
	}
	return C.int(0)
}
