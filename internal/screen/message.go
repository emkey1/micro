package screen

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

func readEnter(reader *bufio.Reader) {
	for {
		b, err := reader.ReadByte()
		if err != nil {
			return
		}
		if b == '\n' || b == '\r' {
			// Swallow the LF in CRLF to keep subsequent reads aligned.
			if b == '\r' {
				if next, err := reader.Peek(1); err == nil && len(next) == 1 && next[0] == '\n' {
					_, _ = reader.ReadByte()
				}
			}
			return
		}
	}
}

// HostAsk is set by a program that has the editor in its own process, where the standard streams are
// nobody's. It shows text where this editor runs and gives the line typed there, or false when nobody
// can answer. It doesn't return when the editor is to leave instead.
var HostAsk func(text string) (string, bool)

// hostPrompt is TermPrompt by way of HostAsk.
func hostPrompt(prompt string, options []string, wait bool) int {
	text := prompt
	for {
		resp, ok := HostAsk(text)
		resp = strings.TrimSpace(resp)
		for i, opt := range options {
			if ok && resp == opt {
				return i
			}
		}
		if !ok || !wait {
			return -1
		}
		text = "Invalid choice.\n\n" + prompt
	}
}

// TermMessage sends a message to the user in the terminal. This usually occurs before
// micro has been fully initialized -- ie if there is an error in the syntax highlighting
// regular expressions
// The function must be called when the Screen is not initialized
// This will write the message, and wait for the user
// to press and key to continue
func TermMessage(msg ...any) {
	if HostAsk != nil {
		HostAsk(fmt.Sprintln(msg...) + "\nPress enter to continue")
		return
	}

	screenb := TempFini()

	fmt.Println(msg...)
	fmt.Print("\nPress enter to continue")

	reader := bufio.NewReader(os.Stdin)
	readEnter(reader)

	TempStart(screenb)
}

// TermPrompt prints a prompt and requests the user for a response
// The result is matched against a list of options and the index of
// the match is returned
// If wait is true, the prompt re-prompts until a valid option is
// chosen, otherwise if wait is false, -1 is returned for no match
func TermPrompt(prompt string, options []string, wait bool) int {
	if HostAsk != nil {
		return hostPrompt(prompt, options, wait)
	}

	screenb := TempFini()

	idx := -1
	// same behavior as do { ... } while (wait && idx == -1)
	for ok := true; ok; ok = wait && idx == -1 {
		reader := bufio.NewReader(os.Stdin)
		fmt.Print(prompt)
		resp, _ := reader.ReadString('\n')
		resp = strings.TrimSpace(strings.TrimRight(resp, "\r"))

		for i, opt := range options {
			if resp == opt {
				idx = i
			}
		}

		if wait && idx == -1 {
			fmt.Println("\nInvalid choice.")
		}
	}

	TempStart(screenb)

	return idx
}

// TermError sends an error to the user in the terminal. Like TermMessage except formatted
// as an error
func TermError(filename string, lineNum int, err string) {
	TermMessage(filename + ", " + strconv.Itoa(lineNum) + ": " + err)
}
