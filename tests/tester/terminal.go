//go:build !windows

package tester

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/uwu-tools/magex/shx"
)

const (
	// terminalTimeout is how long a command run in a terminal may take, so that a
	// prompt that is never answered fails the test instead of hanging it.
	terminalTimeout = 2 * time.Minute

	// hideCursor is printed by a survey prompt once it is ready to read the answer.
	hideCursor = "\x1b[?25l"

	// A survey input prompt asks the terminal for the position of the cursor, and waits for the report.
	// The position only changes how the prompt is drawn, so the top left corner is always reported.
	cursorPositionRequest = "\x1b[6n"
	cursorPositionReport  = "\x1b[1;1R"
)

// PromptAnswer is what the user types in response to an interactive prompt.
type PromptAnswer struct {
	// Prompt is text printed by the prompt. A prompt prints its message again
	// once it is answered, so the text must not be printed by the previous prompt.
	Prompt string

	// Keys are typed once the prompt is ready, for example "\r" to press enter.
	// They must not contain R, because an input prompt reads the cursor position
	// report up to the first R and can drop the keys.
	Keys string
}

// RunPorterInTerminal runs a porter command in a pseudo-terminal, and answers its
// interactive prompts in order. It returns everything printed by the command.
func (t Tester) RunPorterInTerminal(answers []PromptAnswer, args ...string) (output string, err error) {
	t.T.Helper()

	cmd := t.buildPorterCommand(func(cmd *shx.PreparedCommand) {
		// pty.Start only connects the terminal to the streams that are not set
		cmd.Args(args...).Stdout(nil).Stderr(nil)
	})
	t.T.Log(cmd.String())

	terminal, err := pty.Start(cmd.Cmd)
	if err != nil {
		return "", fmt.Errorf("could not start the command in a terminal: %w", err)
	}
	defer terminal.Close()

	timer := time.AfterFunc(terminalTimeout, func() {
		_ = cmd.Cmd.Process.Kill()
		// Stop reading, even if a child process still has the terminal open
		terminal.Close()
	})

	a := &promptAnswerer{terminal: terminal, answers: answers}
	err = a.run()
	if err != nil {
		_ = cmd.Cmd.Process.Kill()
	}
	waitErr := cmd.Cmd.Wait()
	output = a.output.String()

	if !timer.Stop() {
		if len(a.answers) > 0 {
			return output, fmt.Errorf("the command did not finish within %s, it was waiting for the prompt %q", terminalTimeout, a.answers[0].Prompt)
		}
		return output, fmt.Errorf("the command did not finish within %s", terminalTimeout)
	}
	if err != nil {
		return output, err
	}
	if waitErr != nil {
		return output, waitErr
	}
	if len(a.answers) > 0 {
		return output, fmt.Errorf("the command exited before the prompt %q", a.answers[0].Prompt)
	}
	return output, nil
}

// promptAnswerer reads the output of a command running in a terminal, and
// types the answers to its prompts.
type promptAnswerer struct {
	terminal *os.File

	// answers that were not typed yet
	answers []PromptAnswer

	// output printed by the command
	output bytes.Buffer

	// pos is where to look for the next event in the output
	pos int

	// promptShown is true once the next prompt is printed, until it is ready for the answer
	promptShown bool
}

// run reads the output until the command exits.
func (a *promptAnswerer) run() error {
	chunk := make([]byte, 4096)
	for {
		n, readErr := a.terminal.Read(chunk)
		a.output.Write(chunk[:n])

		for {
			handled, err := a.handleNextEvent()
			if err != nil {
				return err
			}
			if !handled {
				break
			}
		}

		if readErr != nil {
			// Linux reports EIO once the command exits
			if errors.Is(readErr, io.EOF) || errors.Is(readErr, syscall.EIO) {
				return nil
			}
			return fmt.Errorf("could not read the output of the command: %w", readErr)
		}
	}
}

// handleNextEvent handles the first event in the output that wasn't handled yet.
// The events are handled in the order they are printed, so that the answer is
// typed before the cursor position is reported to the same prompt.
// It returns false when there is no event to handle.
func (a *promptAnswerer) handleNextEvent() (bool, error) {
	remaining := a.output.Bytes()[a.pos:]

	requestIndex := bytes.Index(remaining, []byte(cursorPositionRequest))

	next := ""
	nextIndex := -1
	if len(a.answers) > 0 {
		next = a.answers[0].Prompt
		if a.promptShown {
			next = hideCursor
		}
		nextIndex = bytes.Index(remaining, []byte(next))
	}

	if requestIndex >= 0 && (nextIndex < 0 || requestIndex < nextIndex) {
		a.pos += requestIndex + len(cursorPositionRequest)
		if _, err := io.WriteString(a.terminal, cursorPositionReport); err != nil {
			return false, fmt.Errorf("could not report the cursor position: %w", err)
		}
		return true, nil
	}

	if nextIndex < 0 {
		return false, nil
	}

	a.pos += nextIndex + len(next)
	if !a.promptShown {
		a.promptShown = true
		return true, nil
	}

	answer := a.answers[0]
	a.answers = a.answers[1:]
	a.promptShown = false
	if _, err := io.WriteString(a.terminal, answer.Keys); err != nil {
		return false, fmt.Errorf("could not answer the prompt %q: %w", answer.Prompt, err)
	}
	return true, nil
}
