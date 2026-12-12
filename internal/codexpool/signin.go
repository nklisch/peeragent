package codexpool

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"sync"

	"github.com/nklisch/peeragent/internal/termtext"
)

// SignInPrompt is what `codex login` asks the person to do, read from its
// output with terminal escapes removed: the address to open and, for a device
// sign-in, the one-time code to enter there. It never holds a credential.
type SignInPrompt struct {
	// Device is true for the device-code flow (`codex login --device-auth`),
	// false for the browser flow, whose sign-in page calls back to Codex's
	// login server on this machine (http://localhost:1455).
	Device bool
	// Link is the address to open: OpenAI's device page, or the browser
	// flow's authorize address.
	Link string
	// LinkWithCode is the device page's address with the code filled in, when
	// Codex prints one.
	LinkWithCode string
	// UserCode is the device flow's one-time code.
	UserCode string
}

// Ready says the prompt holds everything the person needs.
func (p SignInPrompt) Ready() bool {
	if p.Device {
		return p.Link != "" && p.UserCode != ""
	}
	return p.Link != ""
}

var (
	signInURLPattern  = regexp.MustCompile(`https://[^\s<>"'` + "`" + `]+`)
	signInCodePattern = regexp.MustCompile(`\b[A-Z0-9]{4,8}-[A-Z0-9]{4,8}\b`)
	failurePattern    = regexp.MustCompile(`(?i)\b(error|failed|failure|denied|expired|timed out)\b`)
)

// promptReader reads `codex login`'s stdout and stderr: it passes the bytes
// on to the person's output (untouched for an interactive terminal, else as
// plain text) and reads the sign-in prompt and any failure from the plain
// text, line by line.
type promptReader struct {
	mu       sync.Mutex
	out      io.Writer
	plain    *termtext.Writer
	pending  bytes.Buffer
	prompt   SignInPrompt
	onPrompt func(SignInPrompt)
	failure  string
}

func newPromptReader(output io.Writer, passthrough, device bool, onPrompt func(SignInPrompt)) *promptReader {
	if output == nil {
		output = io.Discard
	}
	r := &promptReader{out: output, prompt: SignInPrompt{Device: device}, onPrompt: onPrompt}
	if !passthrough {
		r.out = termtext.NewWriter(output)
	}
	r.plain = termtext.NewWriter(&r.pending)
	return r
}

// Write is safe to call from the stdout and stderr copiers at once.
func (r *promptReader) Write(p []byte) (int, error) {
	r.mu.Lock()
	n, err := r.out.Write(p)
	_, _ = r.plain.Write(p)
	before := r.prompt
	for {
		end := bytes.IndexByte(r.pending.Bytes(), '\n')
		if end < 0 {
			break
		}
		r.line(string(r.pending.Next(end + 1)))
	}
	r.notify(before)
	return n, err
}

// flush reads a last line that had no newline.
func (r *promptReader) flush() {
	r.mu.Lock()
	before := r.prompt
	if r.pending.Len() > 0 {
		r.line(r.pending.String())
		r.pending.Reset()
	}
	r.notify(before)
}

// notify unlocks r and tells onPrompt of a changed prompt.
func (r *promptReader) notify(before SignInPrompt) {
	prompt := r.prompt
	r.mu.Unlock()
	if prompt != before && r.onPrompt != nil {
		r.onPrompt(prompt)
	}
}

func (r *promptReader) line(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	urls := signInURLPattern.FindAllString(line, -1)
	rest := signInURLPattern.ReplaceAllString(line, " ")
	if code := signInCodePattern.FindString(rest); code != "" && r.prompt.UserCode == "" {
		r.prompt.UserCode = code
	}
	for _, url := range urls {
		url = strings.TrimRight(url, ".,;:)]")
		switch {
		case r.prompt.Device && (strings.Contains(url, "user_code=") ||
			(r.prompt.UserCode != "" && strings.Contains(url, r.prompt.UserCode))):
			if r.prompt.LinkWithCode == "" {
				r.prompt.LinkWithCode = url
			}
		case r.prompt.Link == "":
			r.prompt.Link = url
		}
	}
	if len(urls) == 0 && rest == line && signInCodePattern.FindString(line) == "" && failurePattern.MatchString(line) {
		r.failure = line
	}
}

// failureLine is the last line Codex printed that reads as an error, never a
// line holding the sign-in address or code.
func (r *promptReader) failureLine() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.failure
}
