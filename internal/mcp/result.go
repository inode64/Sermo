package mcp

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"sermo/internal/execx"
	"sermo/internal/mcpaccess"
)

const (
	// replyLimit bounds one encoded helper reply, after redaction and JSON
	// escaping have grown the captured streams. It is what execx keeps of the
	// helper's stdout, so a longer reply would never reach SudoCaller whole.
	replyLimit = execx.MaxCommandOutput
	// exitNotActive is sermoctl's answer for a service that is not running: a
	// finding, not a failed request.
	exitNotActive = 1
	programName   = "sermoctl"
	// replacementPair is a redacted value and its marker, as
	// strings.NewReplacer takes them.
	replacementPair = 2
)

// Fields whose command lines a client below backup sees cut to the executable,
// as the dashboard shows them to a guest: arguments can carry secrets.
var commandLineFields = []string{"cmdline", "hook_command"}

// Result is one command's outcome, as the helper returns it.
type Result struct {
	// Data is stdout decoded as JSON; Text is stdout that is not JSON.
	Data any    `json:"data,omitempty"`
	Text string `json:"text,omitempty"`
	// Diagnostics is stderr, or why output was withheld.
	Diagnostics string `json:"diagnostics,omitempty"`
	// Command is the sermoctl command line that ran.
	Command string `json:"command"`
	// ExitCode is sermoctl's: 0 done, 1 service not active, 2 error, 64
	// invalid request, 75 refused (guard, lock, changed identity), 78 invalid
	// configuration.
	ExitCode  int  `json:"exit_code"`
	Truncated bool `json:"truncated"`
}

// failed reports whether the result is an error for the client: anything but
// done or a service found not active.
func (r *Result) failed() bool {
	return r.ExitCode != 0 && r.ExitCode != exitNotActive
}

// limitedBuffer keeps at most limit bytes and remembers that more came.
type limitedBuffer struct {
	buffer   bytes.Buffer
	limit    int
	mu       sync.Mutex
	exceeded bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.exceeded || b.buffer.Len()+len(p) > b.limit {
		b.exceeded = true
		return len(p), nil
	}
	return b.buffer.Write(p) //nolint:wrapcheck // bytes.Buffer.Write never fails
}

func (b *limitedBuffer) content() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String(), b.exceeded
}

// commandLine renders argv as a reader would type it.
func commandLine(argv []string) string {
	words := make([]string, 0, len(argv)+1)
	words = append(words, programName)
	for _, word := range argv {
		if strings.ContainsFunc(word, unicode.IsSpace) || strings.ContainsAny(word, `"'\`) {
			word = strconv.Quote(word)
		}
		words = append(words, word)
	}
	return strings.Join(words, " ")
}

// newResult filters what the command wrote for a client of level.
func newResult(policy mcpaccess.Policy, level mcpaccess.Level, argv []string, exit int, stdout, stderr *limitedBuffer) *Result {
	scrub := newScrubber(policy.Redact)
	result := &Result{Command: scrub.text(commandLine(argv)), ExitCode: exit}
	out, outExceeded := stdout.content()
	errOut, errExceeded := stderr.content()
	if outExceeded || errExceeded {
		result.Truncated = true
		result.Diagnostics = "The output exceeded the mcp.max_output limit and was withheld; narrow the request."
		return result
	}
	result.Diagnostics = scrub.text(strings.TrimSpace(errOut))
	if data, ok := decodeJSON(out); ok {
		result.Data = scrub.value(data, level < mcpaccess.Backup)
	} else {
		result.Text = scrub.text(strings.TrimSpace(out))
	}
	return result
}

// decodeJSON reads one JSON value, keeping the precision of every number.
func decodeJSON(out string) (any, bool) {
	trimmed := strings.TrimSpace(out)
	if trimmed == "" || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil, false
	}
	var data any
	if decodeOne([]byte(trimmed), &data) != nil {
		return nil, false
	}
	return data, true
}

// scrubber replaces the policy's redact strings, the longest first, and
// removes control characters a terminal or a model would act on.
type scrubber struct{ replacer *strings.Replacer }

func newScrubber(redact []string) scrubber {
	ordered := slices.Clone(redact)
	slices.SortStableFunc(ordered, func(a, b string) int { return cmp.Compare(len(b), len(a)) })
	pairs := make([]string, 0, replacementPair*len(ordered))
	for _, value := range ordered {
		pairs = append(pairs, value, "[REDACTED]")
	}
	return scrubber{replacer: strings.NewReplacer(pairs...)}
}

// text strips hidden characters before redacting: one inside a secret would
// keep it from matching, and stripping it afterwards would rejoin it.
func (s scrubber) text(text string) string {
	return s.replacer.Replace(stripControl(text))
}

// hidden reports a character a terminal or a model would act on, or that hides
// or reorders text without showing: controls, format characters such as
// U+200B and U+202E, and the Unicode line and paragraph separators.
func hidden(r rune) bool {
	return unicode.IsControl(r) || unicode.In(r, unicode.Cf, unicode.Zl, unicode.Zp)
}

// stripControl removes hidden characters, keeping line breaks and tabs.
func stripControl(text string) string {
	return strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && hidden(r) {
			return -1
		}
		return r
	}, text)
}

// value scrubs every string, object key and number in data, a decoded JSON
// value, and cuts command lines to their executable when cut is set.
func (s scrubber) value(data any, cut bool) any {
	switch typed := data.(type) {
	case string:
		return s.text(typed)
	case json.Number:
		// A redacted number can only be sent as text.
		if text := s.text(typed.String()); text != typed.String() {
			return text
		}
		return typed
	case []any:
		for i, item := range typed {
			typed[i] = s.value(item, cut)
		}
		return typed
	case map[string]any:
		scrubbed := make(map[string]any, len(typed))
		for key, item := range typed {
			if list, ok := item.([]any); ok && cut && slices.Contains(commandLineFields, key) && len(list) > 1 {
				item = list[:1]
			}
			scrubbed[s.text(key)] = s.value(item, cut)
		}
		return scrubbed
	default:
		return data
	}
}

// encodeReply bounds the wire form of reply; a result too large to send is
// replaced by one that says so.
func encodeReply(reply Reply) ([]byte, error) {
	encoded, err := json.Marshal(reply)
	if err == nil && len(encoded) >= replyLimit && reply.Result != nil {
		reply.Result = &Result{
			Command:     reply.Result.Command,
			ExitCode:    reply.Result.ExitCode,
			Truncated:   true,
			Diagnostics: "The encoded result exceeded the transport limit; narrow the request.",
		}
		encoded, err = json.Marshal(reply)
	}
	if err != nil {
		return nil, fmt.Errorf("encode the MCP reply: %w", err)
	}
	return append(encoded, '\n'), nil
}
