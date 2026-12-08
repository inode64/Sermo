package conn

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	guacdDefaultProtocol = "vnc"
	guacdSelectOp        = "select"
	guacdArgsOp          = "args"
	guacdErrorOp         = "error"
	guacdDisconnectOp    = "disconnect"
	guacdErrorElements   = 3
	guacdInstructionEnd  = ';'
	guacdElementSep      = ','
	guacdLengthSep       = '.'
	// maxGuacdReplyBytes bounds the reply read while looking for ';'; an RDP
	// args list, the longest real reply, is a few KiB.
	maxGuacdReplyBytes = maxProtocolLineBytes
	extraOpcode        = "opcode"
)

// guacdProtocol probes the Apache Guacamole proxy daemon (guacd) natively over
// the Guacamole protocol. It opens the handshake by sending a `select`
// instruction for a protocol (default "vnc", override with `query`) and verifies
// an `args` reply proves that the selected protocol plugin loaded. No auth or
// connection to a remote desktop is attempted.
type guacdProtocol struct{}

func (guacdProtocol) Name() string       { return ProtocolNameGuacd }
func (guacdProtocol) DefaultPort() int   { return defaultPortGuacd }
func (guacdProtocol) RequiresUser() bool { return false }

func (guacdProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	selectProto := cfg.Query
	if selectProto == "" {
		selectProto = guacdDefaultProtocol
	}

	c, err := newProbeTarget(cfg, defaultPortGuacd).openTCP(ctx)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = c.Close() }()

	if _, err := io.WriteString(c, guacInstruction(guacdSelectOp, selectProto)); err != nil {
		return Result{}, probeErr(ProtocolNameGuacd, stepGuacdSelect, err)
	}
	elements, err := readGuacInstruction(c)
	if err != nil {
		return Result{}, probeErr(ProtocolNameGuacd, stepGuacdSelectReply, err)
	}
	opcode := elements[0]
	res := Result{Extra: map[string]string{extraSelect: selectProto, extraOpcode: opcode}}
	switch opcode {
	case guacdArgsOp:
		// Newer guacd versions distinguish an intentional probe disconnect
		// from a failed handshake. The completed reply already proves health.
		_, _ = io.WriteString(c, guacInstruction(guacdDisconnectOp))
		return res, nil
	case guacdErrorOp:
		if len(elements) != guacdErrorElements {
			return Result{}, errors.New("guacd: malformed error reply")
		}
		if elements[2] == guacdStatusServerBusy {
			return busyResult(res, Busy{Code: elements[2], Reason: elements[1]}), nil
		}
		res.Failure = fmt.Sprintf("guacd: select %q rejected: %s (%s)", selectProto, elements[1], elements[2])
		return res, nil
	default:
		return Result{}, fmt.Errorf("guacd: expected args reply, got %q", opcode)
	}
}

// guacInstruction encodes a Guacamole instruction: each element as
// "<length>.<value>", comma-separated, terminated by ';' (e.g.
// "6.select,3.vnc;"). Lengths count Unicode characters, not UTF-8 bytes.
func guacInstruction(elements ...string) string {
	var b strings.Builder
	for i, e := range elements {
		if i > 0 {
			b.WriteByte(guacdElementSep)
		}
		b.WriteString(strconv.Itoa(utf8.RuneCountInString(e)))
		b.WriteByte(guacdLengthSep)
		b.WriteString(e)
	}
	b.WriteByte(guacdInstructionEnd)
	return b.String()
}

// A delimiter inside a length-prefixed value is data. Reading to the first
// semicolon would truncate valid error messages; accepting just the opcode
// would hide a truncated args response from a broken server.
func readGuacInstruction(src io.Reader) ([]string, error) {
	r := bufio.NewReader(io.LimitReader(src, maxGuacdReplyBytes))
	var elements []string
	for {
		length, err := r.ReadString(guacdLengthSep)
		if err != nil {
			return nil, fmt.Errorf("read Guacamole element length: %w", err)
		}
		length = strings.TrimSuffix(length, string(guacdLengthSep))
		if length == "" || strings.Trim(length, "0123456789") != "" {
			return nil, errors.New("invalid Guacamole element length")
		}
		n, err := strconv.Atoi(length)
		if err != nil || n > maxGuacdReplyBytes {
			return nil, errors.New("guacamole element length exceeds reply limit")
		}
		var value strings.Builder
		for range n {
			ch, size, readErr := r.ReadRune()
			if readErr != nil {
				return nil, fmt.Errorf("read Guacamole element: %w", readErr)
			}
			if ch == utf8.RuneError && size == 1 {
				return nil, errors.New("invalid UTF-8 in Guacamole element")
			}
			value.WriteRune(ch)
		}
		elements = append(elements, value.String())
		sep, err := r.ReadByte()
		if err != nil {
			return nil, fmt.Errorf("read Guacamole delimiter: %w", err)
		}
		switch sep {
		case guacdInstructionEnd:
			return elements, nil
		case guacdElementSep:
		default:
			return nil, errors.New("invalid Guacamole element delimiter")
		}
	}
}
