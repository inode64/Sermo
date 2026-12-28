package conn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"strconv"
)

const (
	mqttClientID                          = "sermo-check"
	mqttProtocolName                      = "MQTT"
	mqttDisconnect                        = "\xe0\x00"
	mqttConnackNameAccepted               = "accepted"
	mqttConnackNameBadCredentials         = "bad-username-or-password"
	mqttConnackNameIDRejected             = "identifier-rejected"
	mqttConnackNameNotAuthorized          = "not-authorized"
	mqttConnackNameServerUnavailable      = "server-unavailable"
	mqttConnackNameUnacceptableProto      = "unacceptable-protocol-version"
	mqttConnackCodeAccepted          byte = 0
	mqttConnackCodeUnacceptableProto byte = 1
	mqttConnackCodeIDRejected        byte = 2
	mqttConnackCodeServerUnavailable byte = 3
	mqttConnackCodeBadCredentials    byte = 4
	mqttConnackCodeNotAuthorized     byte = 5
	mqttConnackPacketType            byte = 0x20
	mqttConnackSessionPresent        byte = 0x01
	mqttConnectCleanSession          byte = 0x02
	mqttConnectPacketType            byte = 0x10
	mqttConnectPasswordFlag          byte = 0x40
	mqttConnectUserFlag              byte = 0x80
	mqttProtocolLevel311             byte = 0x04
	mqttRemainingLengthBase               = 128
	mqttRemainingLengthMoreFlag      byte = 0x80
	mqttStringLengthShift                 = 8
	mqttKeepAliveSeconds                  = 60
)

const (
	mqttPacketTypeOffset         = 0
	mqttConnackMinBytes          = 4
	mqttConnackSessionFlagOffset = 2
	mqttConnackReturnCodeOffset  = 3
)

// mqttProtocol probes an MQTT broker natively (MQTT 3.1.1): it performs the
// CONNECT handshake and verifies the broker answers with a CONNACK accepting the
// connection (return code 0). With no credentials it is an anonymous connect;
// `user`/`password` authenticate. `tls` enables MQTTS (port 8883). A CONNACK is
// proof the broker speaks MQTT; return code 3 (server unavailable) is a busy
// verdict, any other non-zero code (refused) fails the check with the reason.
type mqttProtocol struct{}

func (mqttProtocol) Name() string       { return ProtocolNameMQTT }
func (mqttProtocol) DefaultPort() int   { return defaultPortMQTT }
func (mqttProtocol) RequiresUser() bool { return false }

func (mqttProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	c, err := newProbeTarget(cfg).openStream(ctx)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = c.Close() }()

	connect, err := buildMQTTConnect(cfg.User, cfg.Password)
	if err != nil {
		return Result{}, err
	}
	if _, err := c.Write(connect); err != nil {
		return Result{}, probeErr(ProtocolNameMQTT, stepMQTTConnect, err)
	}
	var ack [mqttConnackMinBytes]byte
	if _, err := io.ReadFull(c, ack[:]); err != nil {
		return Result{}, probeErr(ProtocolNameMQTT, stepMQTTConnack, err)
	}
	code, sessionPresent, err := parseMQTTConnack(ack[:])
	if err != nil {
		return Result{}, err
	}
	if code == mqttConnackCodeServerUnavailable {
		return busyResult(Result{}, Busy{Code: strconv.Itoa(int(code)), Reason: mqttConnackName(code)}), nil
	}
	if code != mqttConnackCodeAccepted {
		return Result{}, fmt.Errorf("MQTT connection refused: %s", mqttConnackName(code))
	}
	// Best effort: to the broker, closing without DISCONNECT is a lost
	// connection, which it logs on every cycle.
	_, _ = io.WriteString(c, mqttDisconnect)
	extra := map[string]string{extraConnack: mqttConnackName(code)}
	if sessionPresent {
		extra[extraSession] = strconv.FormatBool(true)
	}
	return Result{Extra: extra}, nil
}

// ValidateMQTTCredentials rejects a password without a user. MQTT 3.1.1
// forbids the password flag without the user name flag; a broker closes such a
// CONNECT, which would surface as a confusing EOF on every probe.
func ValidateMQTTCredentials(user, password string) error {
	if password != "" && user == "" {
		return errors.New("mqtt password requires a user (MQTT 3.1.1)")
	}
	return nil
}

// buildMQTTConnect builds an MQTT 3.1.1 CONNECT packet with a clean session and
// optional username/password.
func buildMQTTConnect(user, pass string) ([]byte, error) {
	if err := ValidateMQTTCredentials(user, pass); err != nil {
		return nil, err
	}
	var vh bytes.Buffer
	if err := writeMQTTString(&vh, mqttProtocolName); err != nil {
		return nil, err
	}
	vh.WriteByte(mqttProtocolLevel311)
	flags := mqttConnectCleanSession
	if user != "" {
		flags |= mqttConnectUserFlag
	}
	if pass != "" {
		flags |= mqttConnectPasswordFlag
	}
	vh.WriteByte(flags)
	vh.WriteByte(byte(mqttKeepAliveSeconds >> mqttStringLengthShift))
	vh.WriteByte(byte(mqttKeepAliveSeconds))
	for _, field := range []string{mqttClientID, user, pass} {
		if field == "" {
			continue
		}
		if err := writeMQTTString(&vh, field); err != nil {
			return nil, err
		}
	}

	var pkt bytes.Buffer
	pkt.WriteByte(mqttConnectPacketType)
	if err := writeMQTTRemainingLength(&pkt, vh.Len()); err != nil {
		return nil, err
	}
	pkt.Write(vh.Bytes())
	return pkt.Bytes(), nil
}

// writeMQTTString writes a 2-byte big-endian length-prefixed UTF-8 string.
func writeMQTTString(b *bytes.Buffer, s string) error {
	length, err := wireUint16(ProtocolNameMQTT, "string length", len(s))
	if err != nil {
		return err
	}
	b.Write(binary.BigEndian.AppendUint16(nil, length))
	b.WriteString(s)
	return nil
}

// writeMQTTRemainingLength writes the MQTT variable-length "remaining length".
func writeMQTTRemainingLength(b *bytes.Buffer, n int) error {
	for {
		d, err := wireByte(ProtocolNameMQTT, "remaining length digit", n%mqttRemainingLengthBase)
		if err != nil {
			return err
		}
		n /= mqttRemainingLengthBase
		if n > 0 {
			d |= mqttRemainingLengthMoreFlag
		}
		b.WriteByte(d)
		if n == 0 {
			return nil
		}
	}
}

// parseMQTTConnack reads a CONNACK packet: the connect return code and the
// session-present flag.
func parseMQTTConnack(b []byte) (code byte, sessionPresent bool, err error) {
	if len(b) < mqttConnackMinBytes {
		return 0, false, errors.New("short MQTT CONNACK")
	}
	if b[mqttPacketTypeOffset] != mqttConnackPacketType {
		return 0, false, fmt.Errorf("not an MQTT CONNACK (0x%02x)", b[mqttPacketTypeOffset])
	}
	return b[mqttConnackReturnCodeOffset], b[mqttConnackSessionFlagOffset]&mqttConnackSessionPresent != 0, nil
}

// mqttConnackNames names each CONNACK return code (MQTT 3.1.1).
var mqttConnackNames = map[byte]string{
	mqttConnackCodeAccepted:          mqttConnackNameAccepted,
	mqttConnackCodeUnacceptableProto: mqttConnackNameUnacceptableProto,
	mqttConnackCodeIDRejected:        mqttConnackNameIDRejected,
	mqttConnackCodeServerUnavailable: mqttConnackNameServerUnavailable,
	mqttConnackCodeBadCredentials:    mqttConnackNameBadCredentials,
	mqttConnackCodeNotAuthorized:     mqttConnackNameNotAuthorized,
}

// mqttConnackName names a CONNACK return code (MQTT 3.1.1).
func mqttConnackName(code byte) string {
	return codeName(code, mqttConnackNames, "code-%d")
}
