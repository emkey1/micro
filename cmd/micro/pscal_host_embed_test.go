//go:build pscal_embed && darwin

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/micro-editor/micro/v2/internal/screen"
	"github.com/micro-editor/micro/v2/internal/shell"
	"github.com/micro-editor/micro/v2/internal/util"
	"github.com/micro-editor/tcell/v2"
)

// Editors as an app runs them: several in this process, each on descriptors of its own.

type testEditor struct {
	t       *testing.T
	name    string
	session uint64
	keys    *os.File // what is typed
	dir     string   // its task's directory
	status  chan int

	mu     sync.Mutex
	rt     *pscalRuntimeState
	shown  strings.Builder // what it wrote on its terminal
	output strings.Builder // what its task prints once it has ended
	notes  []string        // what it told the host about its input
}

var (
	testEditorsMu sync.Mutex
	testEditors   = map[uint64]*testEditor{}
	testStarting  []*testEditor
	testFDs       = map[uint64][2]int{}
	testSession   uint64
	testHost      sync.Once
)

// becomeHost puts the tests in the place of the app that has the editors.
func becomeHost() {
	pscalLaunchContext = func(rt *pscalRuntimeState) {
		testEditorsMu.Lock()
		defer testEditorsMu.Unlock()
		e := testStarting[0]
		testStarting = testStarting[1:]
		e.mu.Lock()
		e.rt = rt
		e.mu.Unlock()
		rt.sessionID = e.session
		rt.tcellInFD, rt.tcellOutFD = testFDs[e.session][0], testFDs[e.session][1]
	}
	// The host's part: names without a directory are for the one of the editor that works.
	pscalNoteBound = func(rt *pscalRuntimeState) {
		if e := testEditorOf(rt); e != nil {
			_ = os.Chdir(e.dir)
		}
	}
	pscalWriteOutput = func(text string) {
		if e := testEditorOf(pscalBound); e != nil && text != "" {
			e.mu.Lock()
			e.output.WriteString(text)
			e.mu.Unlock()
		}
	}
	note := func(what string) func(*pscalRuntimeState) {
		return func(rt *pscalRuntimeState) {
			if e := testEditorOf(rt); e != nil {
				e.mu.Lock()
				e.notes = append(e.notes, what)
				e.mu.Unlock()
			}
		}
	}
	pscalInputReady, pscalInputBegun = note("ready"), note("begun")
	pscalInputFinished, pscalInputClosed = note("finished"), note("closed")
}

// homeForTest gives the test's editors a home of their own and says where they have their settings.
func homeForTest(t *testing.T) string {
	t.Helper()
	home := dirForTest(t)
	t.Setenv("PSCALI_WORKDIR", home)
	t.Setenv("COLUMNS", "80")
	t.Setenv("LINES", "24")
	t.Setenv("TERM", "xterm-256color")
	config := filepath.Join(home, ".config", "micro")
	if err := os.MkdirAll(config, 0o755); err != nil {
		t.Fatal(err)
	}
	return config
}

func testEditorOf(rt *pscalRuntimeState) *testEditor {
	if rt == nil {
		return nil
	}
	testEditorsMu.Lock()
	defer testEditorsMu.Unlock()
	return testEditors[rt.sessionID]
}

func pipeForTest(t *testing.T) (int, *os.File) {
	t.Helper()
	fds := make([]int, 2)
	if err := syscall.Pipe(fds); err != nil {
		t.Fatal(err)
	}
	return fds[0], os.NewFile(uintptr(fds[1]), "keys")
}

// startEditor starts micro in DIR with ARGS.
func startEditor(t *testing.T, dir string, args ...string) *testEditor {
	t.Helper()
	testHost.Do(becomeHost)
	keysRead, keys := pipeForTest(t)
	shown := make([]int, 2)
	if err := syscall.Pipe(shown); err != nil {
		t.Fatal(err)
	}
	testEditorsMu.Lock()
	testSession++
	e := &testEditor{t: t, name: fmt.Sprintf("editor %d", testSession), session: testSession, keys: keys, dir: dir, status: make(chan int, 1)}
	testEditors[e.session] = e
	testFDs[e.session] = [2]int{keysRead, shown[1]}
	testStarting = append(testStarting, e)
	testEditorsMu.Unlock()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := syscall.Read(shown[0], buf)
			if err == syscall.EINTR {
				continue
			}
			if n <= 0 {
				return
			}
			e.mu.Lock()
			e.shown.Write(buf[:n])
			e.mu.Unlock()
		}
	}()
	go func() {
		e.status <- pscalRunEmbedded(append([]string{"micro"}, args...))
		_ = syscall.Close(shown[1])
	}()
	t.Cleanup(func() {
		if e.status != nil {
			pscalHangUp(e.session)
			e.ends()
		}
		keys.Close()
	})
	return e
}

var escapeForTest = regexp.MustCompile("\x1b(\\[[0-9;?<>=]*[a-zA-Z]|\\][^\x07\x1b]*(\x07|\x1b\\\\)|[()][A-Z0-9]|[=>78])")

// text is what is to be seen: the lines of its screen, or what it wrote while it has none.
func (e *testEditor) text() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var scr tcell.Screen
	if e.rt != nil {
		pscalRuntimeRegistryMu.Lock()
		scr = e.rt.screen
		pscalRuntimeRegistryMu.Unlock()
	}
	if scr == nil {
		return escapeForTest.ReplaceAllString(e.shown.String(), "")
	}
	var lines []string
	width, height := scr.Size()
	for y := 0; y < height; y++ {
		var line strings.Builder
		for x := 0; x < width; x++ {
			r, _, _, _ := scr.GetContent(x, y)
			line.WriteRune(r)
		}
		lines = append(lines, strings.TrimRight(line.String(), " "))
	}
	return strings.Join(lines, "\n")
}

func (e *testEditor) waitFor(what string) {
	e.t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if strings.Contains(e.text(), what) {
			return
		}
	}
	shown, state := e.text(), "it runs"
	select {
	case status := <-e.status:
		state = fmt.Sprintf("it ended with status %d", status)
		e.status <- status
	default:
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.t.Fatalf("%s never showed %q, but %q; %s, printed %q, told %v", e.name, what, strings.Join(strings.Fields(shown), " "), state, e.output.String(), e.notes)
}

func (e *testEditor) typeKeys(keys string) {
	e.t.Helper()
	if _, err := e.keys.WriteString(keys); err != nil {
		e.t.Fatal(err)
	}
}

// ends waits for the end and says with which status, and what the task prints then.
func (e *testEditor) ends() (int, string) {
	e.t.Helper()
	select {
	case status := <-e.status:
		e.status = nil
		e.mu.Lock()
		defer e.mu.Unlock()
		return status, e.output.String()
	case <-time.After(10 * time.Second):
		e.t.Fatalf("%s doesn't end; it shows %q", e.name, e.text())
	}
	return 0, ""
}

func (e *testEditor) runs() bool {
	select {
	case status := <-e.status:
		e.status <- status
		return false
	case <-time.After(300 * time.Millisecond):
		return true
	}
}

// waitForText waits until the file at PATH has that text. A new one is there, and empty, a moment before.
func waitForText(t *testing.T, path, want string) {
	t.Helper()
	var text []byte
	var err error
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if text, err = os.ReadFile(path); err == nil && string(text) == want {
			return
		}
	}
	t.Fatalf("%s has %q, want %q (%v)", path, text, want, err)
}

// backupOf is where micro keeps the unsaved text of PATH.
func backupOf(config, path string) string {
	name, _ := util.DetermineEscapePath(filepath.Join(config, "backups"), path)
	return name
}

func fileForTest(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func dirForTest(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestEmbeddedQuits(t *testing.T) {
	homeForTest(t)
	dir := dirForTest(t)
	fileForTest(t, dir, "a.txt", "alpha\n")
	e := startEditor(t, dir, "a.txt")
	e.waitFor("alpha")
	e.typeKeys("\x11")
	if status, output := e.ends(); status != 0 || output != "" {
		t.Fatalf("status %d, printed %q", status, output)
	}
	e.leftItsTerminal()
}

// leftItsTerminal looks for the way back from the editor's screen, and that no key is taken any more.
func (e *testEditor) leftItsTerminal() {
	e.t.Helper()
	e.mu.Lock()
	defer e.mu.Unlock()
	if !strings.Contains(e.shown.String(), "\x1b[?1049l") {
		e.t.Errorf("the terminal is left on the editor's screen")
	}
	if last := e.notes[len(e.notes)-1]; last != "closed" {
		e.t.Errorf("the host's last word on the input is %q", last)
	}
}

func TestHangUpEndsTheEditorAndKeepsTheText(t *testing.T) {
	config := homeForTest(t)
	dir := dirForTest(t)
	path := fileForTest(t, dir, "a.txt", "alpha\n")
	e := startEditor(t, dir, "a.txt")
	e.waitFor("alpha")
	e.typeKeys("unsaved ")
	e.waitFor("unsaved")
	if !pscalHangUp(e.session) {
		t.Fatal("nobody to hang up on")
	}
	e.ends()
	e.leftItsTerminal()
	if text, _ := os.ReadFile(path); string(text) != "alpha\n" {
		t.Errorf("the file has %q", text)
	}
	if text, err := os.ReadFile(backupOf(config, path)); err != nil || !strings.Contains(string(text), "unsaved alpha") {
		t.Errorf("the backup has %q (%v)", text, err)
	}
	if pscalHangUp(e.session) {
		t.Error("an editor that has ended is still known")
	}
}

func TestHangUpWakesAQuestion(t *testing.T) {
	config := homeForTest(t)
	dir := dirForTest(t)
	path := fileForTest(t, dir, "a.txt", "alpha\n")
	makeBackup(t, config, path, "beta\n")
	e := startEditor(t, dir, "a.txt")
	e.waitFor("[a]bort")
	pscalHangUp(e.session)
	e.ends()
	if _, err := os.Stat(backupOf(config, path)); err != nil {
		t.Errorf("the backup is gone: %v", err)
	}
}

func makeBackup(t *testing.T, config, path, text string) {
	t.Helper()
	backup := backupOf(config, path)
	if err := os.MkdirAll(filepath.Dir(backup), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backup, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBackupQuestion(t *testing.T) {
	for _, c := range []struct{ name, answer, shows, file string }{
		{"recover", "r\r", "beta", "alpha\n"},
		{"recover, Return as a line feed", "r\n", "beta", "alpha\n"},
		{"ignore", "i\r", "alpha", "alpha\n"},
		{"wrong first", "x\rr\r", "beta", "alpha\n"},
		{"corrected", "i\x7fr\r", "beta", "alpha\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			config := homeForTest(t)
			dir := dirForTest(t)
			path := fileForTest(t, dir, "a.txt", c.file)
			makeBackup(t, config, path, "beta\n")
			e := startEditor(t, dir, "a.txt")
			e.waitFor("A backup was detected for")
			e.waitFor("[a]bort")
			if strings.HasPrefix(c.answer, "x") {
				e.typeKeys("x\r")
				e.waitFor("Invalid choice.")
				e.typeKeys(strings.TrimPrefix(c.answer, "x\r"))
			} else {
				e.typeKeys(c.answer)
			}
			e.waitFor(c.shows)
			e.waitFor("a.txt")
			e.typeKeys("\x11")
			if c.shows == "beta" {
				e.waitFor("Save changes") // what was recovered is not in the file yet
				e.typeKeys("n")
			}
			e.ends()
		})
	}
}

func TestBackupQuestionAbortsAndLeaves(t *testing.T) {
	for _, c := range []struct{ name, answer string }{{"abort", "a\r"}, {"ctrl-c", "\x03"}} {
		t.Run(c.name, func(t *testing.T) {
			config := homeForTest(t)
			dir := dirForTest(t)
			path := fileForTest(t, dir, "a.txt", "alpha\n")
			makeBackup(t, config, path, "beta\n")
			e := startEditor(t, dir, "a.txt")
			e.waitFor("[a]bort")
			e.typeKeys(c.answer)
			if c.name == "abort" {
				e.waitFor("No name")
				e.typeKeys("\x11")
			}
			e.ends()
			if _, err := os.Stat(backupOf(config, path)); err != nil {
				t.Errorf("the backup is gone: %v", err)
			}
		})
	}
}

func TestQuestionBeforeThereIsAScreen(t *testing.T) {
	config := homeForTest(t)
	fileForTest(t, config, "settings.json", "{ \"tabsize\": \n")
	dir := dirForTest(t)
	fileForTest(t, dir, "a.txt", "alpha\n")
	e := startEditor(t, dir, "a.txt")
	e.waitFor("Error reading settings.json")
	e.waitFor("Press enter to continue")
	e.typeKeys("\r")
	e.waitFor("alpha")
	e.typeKeys("\x11")
	e.ends()
}

func TestBrokenBindingsAreShownAndTheEditorGoesOn(t *testing.T) {
	config := homeForTest(t)
	fileForTest(t, config, "bindings.json", "{ \"Ctrl-y\": \n")
	dir := dirForTest(t)
	fileForTest(t, dir, "a.txt", "alpha\n")
	e := startEditor(t, dir, "a.txt")
	e.waitFor("Error reading bindings.json")
	e.typeKeys("\r")
	e.waitFor("alpha")
	e.typeKeys("\x11")
	e.ends()
}

func TestAQuestionLeavesTheOtherEditorsAlone(t *testing.T) {
	config := homeForTest(t)
	dir := dirForTest(t)
	path := fileForTest(t, dir, "a.txt", "alpha\n")
	fileForTest(t, dir, "b.txt", "bravo\n")
	makeBackup(t, config, path, "beta\n")
	asks := startEditor(t, dir, "a.txt")
	asks.waitFor("[a]bort")
	other := startEditor(t, dir, "b.txt")
	other.waitFor("bravo")
	other.typeKeys("typed ")
	other.waitFor("typed")
	asks.typeKeys("r\r")
	asks.waitFor("beta")
	if !other.runs() {
		t.Fatal("the other editor has ended")
	}
}

func TestEachEditorHasItsOwnState(t *testing.T) {
	homeForTest(t)
	one, two := dirForTest(t), dirForTest(t)
	fileForTest(t, one, "a.txt", "alpha\n")
	fileForTest(t, two, "b.txt", "bravo\n")
	first := startEditor(t, one, "a.txt")
	first.waitFor("alpha")
	second := startEditor(t, two, "b.txt")
	second.waitFor("bravo")

	// A new file lands where the editor was started.
	first.typeKeys("\x05")
	first.waitFor("\n>")
	first.typeKeys("save new.txt\r")
	waitForText(t, filepath.Join(one, "new.txt"), "alpha\n")
	if _, err := os.Stat(filepath.Join(two, "new.txt")); err == nil {
		t.Error("the file went to the other editor's directory")
	}

	// The end of one leaves the other working, down to its first key.
	first.typeKeys("\x11")
	first.ends()
	if !second.runs() {
		t.Fatal("the second editor ended with the first")
	}
	second.typeKeys("\x11")
	if status, _ := second.ends(); status != 0 {
		t.Errorf("status %d", status)
	}
}

func TestAutosaveIsForTheEditorThatHasIt(t *testing.T) {
	homeForTest(t)
	dir := dirForTest(t)
	saves := fileForTest(t, dir, "a.txt", "alpha\n")
	doesNot := fileForTest(t, dir, "b.txt", "bravo\n")
	first := startEditor(t, dir, "-autosave", "0.2", "a.txt")
	first.waitFor("alpha")
	second := startEditor(t, dir, "b.txt")
	second.waitFor("bravo")
	second.typeKeys("kept ")
	second.waitFor("kept")
	first.typeKeys("saved ")
	first.waitFor("saved")
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if text, _ := os.ReadFile(saves); strings.HasPrefix(string(text), "saved ") {
			break
		}
	}
	if text, _ := os.ReadFile(saves); string(text) != "saved alpha\n" {
		t.Errorf("a.txt has %q", text)
	}
	if text, _ := os.ReadFile(doesNot); string(text) != "bravo\n" {
		t.Errorf("b.txt has %q", text)
	}
}

func TestShellCommandShowsWhatItPrints(t *testing.T) {
	homeForTest(t)
	dir := dirForTest(t)
	fileForTest(t, dir, "a.txt", "alpha\n")
	e := startEditor(t, dir, "a.txt")
	e.waitFor("alpha")
	e.typeKeys("\x02")
	e.waitFor("\n$")
	e.typeKeys("printf 'one\\ntwo\\n'\r")
	e.waitFor("one\ntwo\n")
	e.waitFor("Press enter to continue")
	e.typeKeys("\r")
	e.waitFor("alpha")

	e.typeKeys("\x02")
	e.waitFor("\n$")
	e.typeKeys("no-such-command-here\r")
	e.waitFor("executable file not found")
	e.waitFor("Press enter to continue")
	e.typeKeys("\r")
	e.waitFor("alpha")

	e.typeKeys("\x02")
	e.waitFor("\n$")
	e.typeKeys("sleep 100\r")
	e.waitFor("Ctrl-c ends it")
	e.typeKeys("\x03")
	e.waitFor("Press enter to continue")
	e.typeKeys("\r")
	e.waitFor("alpha")
	e.typeKeys("\x11")
	e.ends()
}

func TestTheProcessKeepsItsHome(t *testing.T) {
	home := pscalLookupEnv("HOME")
	homeForTest(t)
	e := startEditor(t, dirForTest(t))
	e.waitFor("No name")
	if os.Getenv("HOME") != os.Getenv("PSCALI_WORKDIR") {
		t.Errorf("micro's home is %q", os.Getenv("HOME"))
	}
	if now := pscalLookupEnv("HOME"); now != home {
		t.Errorf("the process's home was %q and is %q", home, now)
	}
	if now := pscalLookupEnv("MICRO_CONFIG_HOME"); now != "" {
		t.Errorf("the process has a MICRO_CONFIG_HOME now, %q", now)
	}
}

func TestCommandsRunInTheEditorsDirectory(t *testing.T) {
	dir := dirForTest(t)
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	cmd := shell.Command("sh", "-c", `pwd; echo "$1"`, "sh", "two  words")
	if err := os.Chdir("/"); err != nil {
		t.Fatal(err)
	}
	out, err := cmd.Output()
	if err != nil || string(out) != dir+"\ntwo  words\n" {
		t.Errorf("printed %q (%v)", out, err)
	}
	if _, err := shell.ExecCommand("no-such-command-here"); err == nil || !strings.Contains(err.Error(), "executable file not found") {
		t.Errorf("a command that isn't there: %v", err)
	}
	run, err := shell.RunBackgroundShell("echo one")
	if err != nil || run() != "one\n" || run() != "one\n" {
		t.Errorf("a command in the background: %v", err)
	}
}

// A helper's redraw is for the editor that it works for, whichever is bound by then.
func TestRedrawerKeepsItsScreen(t *testing.T) {
	before := screen.DrawChan()
	defer screen.BindDrawChan(before)
	mine, other := make(chan bool, 1), make(chan bool, 1)
	screen.BindDrawChan(mine)
	redraw := screen.Redrawer()
	screen.BindDrawChan(other)
	redraw()
	if len(mine) != 1 || len(other) != 0 {
		t.Errorf("%d for its own screen, %d for the other", len(mine), len(other))
	}
}

func TestOptionsThatOnlyPrint(t *testing.T) {
	homeForTest(t)
	dir := dirForTest(t)
	for _, c := range []struct {
		args   []string
		status int
		prints string
	}{
		{[]string{"-version"}, 0, "Version:"},
		{[]string{"-options"}, 0, "-tabsize value"},
		{[]string{"-help"}, 0, "Usage: micro"},
		{[]string{"-no-such-option"}, 2, "flag provided but not defined: -no-such-option"},
	} {
		t.Run(c.args[0], func(t *testing.T) {
			e := startEditor(t, dir, c.args...)
			status, output := e.ends()
			if status != c.status || !strings.Contains(output, c.prints) {
				t.Errorf("status %d, printed %q", status, output)
			}
		})
	}
}

func TestCleanAsksOnTheTerminal(t *testing.T) {
	homeForTest(t)
	dir := dirForTest(t)
	e := startEditor(t, dir, "-clean")
	e.waitFor("Cleaning your configuration directory")
	e.waitFor("Continue [Y/n]:")
	e.typeKeys("n\r")
	if status, output := e.ends(); status != 0 || !strings.Contains(output, "Stopping early") {
		t.Errorf("status %d, printed %q", status, output)
	}
}

func TestWrap(t *testing.T) {
	for _, c := range []struct {
		text  string
		width int
		want  string
	}{
		{"one two three", 8, "one two |three"},
		{"abcdefghij", 4, "abcd|efgh|ij"},
		{"a\n\nb", 10, "a||b"},
		{"日本語", 4, "日本|語"},
		{"abc", 0, "a|b|c"},
	} {
		if got := strings.Join(pscalWrap(c.text, c.width), "|"); got != c.want {
			t.Errorf("%q in %d columns: %q", c.text, c.width, got)
		}
	}
}

func TestHomeIsTheHostsOwn(t *testing.T) {
	t.Setenv("PSCALI_WORKDIR", "")
	t.Setenv("PSCALI_CONTAINER_ROOT", "")
	t.Setenv("HOME", "/Users/somebody")
	t.Setenv("PSCAL_MICRO_EMBEDDED", "1")
	for _, c := range []struct {
		home string
		args []string
	}{
		{"/app/Documents/home", []string{"micro", "-config-dir", "/app/Documents/home/.config/micro", "a.txt"}},
		{"/app/Documents/home", []string{"micro", "-config-dir", "/app/Documents/home/.config/micro", "-config-dir", "/mine"}},
		{"/Users/somebody", []string{"micro", "-config-dir", "/mine", "a.txt"}},
		{"/Users/somebody", []string{"micro"}},
	} {
		if got := pscalResolveWorkdir(c.args); got != c.home {
			t.Errorf("%v: home %q, not %q", c.args, got, c.home)
		}
	}
	for path, want := range map[string]string{"~/a.txt": "/Users/somebody/a.txt", "~": "/Users/somebody", "/~/a": "/~/a"} {
		if got, err := util.ReplaceHome(path); err != nil || got != want {
			t.Errorf("%s: %q, not %q (%v)", path, got, want, err)
		}
	}
}
