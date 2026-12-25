package action

import "github.com/micro-editor/micro/v2/internal/buffer"

// InfoBar is the global info bar.
var InfoBar *InfoPane

// LogBufPane is a global log buffer.
var LogBufPane *BufPane

// InitGlobals initializes the log buffer and the info bar
func InitGlobals() {
	// Quitting an embedded editor leaves from inside the key's action, before the key is cleared, and
	// the next one in the process started with it half typed: its first Ctrl-q did nothing.
	for _, bindings := range []*KeyTree{BufBindings, InfoBindings, InfoBufBindings, TermBindings} {
		bindings.ResetEvents()
	}
	InfoBar = NewInfoBar()
	buffer.LogBuf = buffer.NewBufferFromString("", "", buffer.BTLog)
	buffer.LogBuf.SetName("Log")
}

// GetInfoBar returns the infobar pane
func GetInfoBar() *InfoPane {
	return InfoBar
}

// WriteLog writes a string to the log buffer
func WriteLog(s string) {
	buffer.WriteLog(s)
	if LogBufPane != nil {
		LogBufPane.CursorEnd()
	}
}

// OpenLogBuf opens the log buffer from the current bufpane
// If the current bufpane is a log buffer nothing happens,
// otherwise the log buffer is opened in a horizontal split
func (h *BufPane) OpenLogBuf() {
	LogBufPane = h.HSplitBuf(buffer.LogBuf)
	LogBufPane.CursorEnd()
}
