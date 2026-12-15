package conn

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"sermo/internal/units"
)

// openvswitchProtocol probes Open vSwitch's configuration database server
// (ovsdb-server) over the OVSDB management protocol (RFC 7047), a JSON-RPC
// dialogue. It issues a `list_dbs` request and requires the `Open_vSwitch`
// database, then follows up with a `transact` select that must read its root row
// from the Open_vSwitch table. This proves the intended database is served and
// readable, rather than merely proving that an OVSDB endpoint is listening. The
// optional `ovs_version` is reported when populated. ovsdb-server listens on a
// Unix socket (set `socket`, commonly
// /run/openvswitch/db.sock) or TCP (default port 6640); `tls` enables SSL.
// No auth.
type openvswitchProtocol struct{}

func (openvswitchProtocol) Name() string       { return ProtocolNameOpenVSwitch }
func (openvswitchProtocol) DefaultPort() int   { return defaultPortOpenVSwitch }
func (openvswitchProtocol) RequiresUser() bool { return false }

const (
	ovsdbColumnVersion       = "ovs_version"
	ovsdbDatabaseOpenVSwitch = "Open_vSwitch"
	ovsdbFieldColumns        = "columns"
	ovsdbFieldID             = "id"
	ovsdbFieldMethod         = "method"
	ovsdbFieldOp             = "op"
	ovsdbFieldParams         = "params"
	ovsdbFieldTable          = "table"
	ovsdbFieldWhere          = "where"
	ovsdbIDListDatabases     = "0"
	ovsdbIDTransact          = "1"
	ovsdbMethodListDatabases = "list_dbs"
	ovsdbMethodTransact      = "transact"
	ovsdbOpSelect            = "select"
	ovsdbProbeMaxResponses   = 8
	ovsdbTableOpenVSwitch    = ovsdbDatabaseOpenVSwitch

	ovsdbFirstResultIndex = 0
	ovsdbFirstRowIndex    = 0

	// maxOVSDBResponseBytes bounds everything read in one probe; the real
	// list_dbs and single-column select replies are a few hundred bytes.
	maxOVSDBResponseBytes = units.BytesPerMiB
)

func (openvswitchProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	c, err := newProbeTarget(cfg, defaultPortOpenVSwitch).openStream(ctx)
	if err != nil {
		return Result{}, err
	}
	defer func() { _ = c.Close() }()

	enc := json.NewEncoder(c)
	// Bound the decoder: a peer that never finishes a JSON value would
	// otherwise grow its buffer until the deadline.
	dec := json.NewDecoder(io.LimitReader(c, maxOVSDBResponseBytes))

	// list_dbs proves the server is up and reports the databases it serves.
	var dbs []string
	if err := ovsdbCall(enc, dec, ovsdbIDListDatabases, ovsdbMethodListDatabases, []any{}, &dbs); err != nil {
		return Result{}, err
	}
	extra := map[string]string{}
	if len(dbs) > 0 {
		extra[extraDatabases] = strings.Join(dbs, ",")
	}

	if !slices.Contains(dbs, ovsdbDatabaseOpenVSwitch) {
		return Result{}, fmt.Errorf("ovsdb does not serve %s database", ovsdbDatabaseOpenVSwitch)
	}
	version, err := ovsdbVersion(enc, dec)
	if err != nil {
		return Result{}, err
	}
	return Result{Version: version, Extra: extra}, nil
}

// ovsdbResponse is a JSON-RPC response from ovsdb-server. Method is set only on
// requests the server interleaves (e.g. an echo keepalive), never on a reply.
type ovsdbResponse struct {
	ID     jsontext.Value `json:"id"`
	Result jsontext.Value `json:"result"`
	Error  jsontext.Value `json:"error"`
	Method string         `json:"method"`
}

// ovsdbCall sends a JSON-RPC request and decodes the matching reply's result
// into out (when non-nil). It skips any request the server interleaves, matching
// the reply by id.
func ovsdbCall(enc *json.Encoder, dec *json.Decoder, id, method string, params []any, out any) error {
	if err := enc.Encode(map[string]any{ovsdbFieldMethod: method, ovsdbFieldParams: params, ovsdbFieldID: id}); err != nil {
		return probeErr(ProtocolNameOpenVSwitch, stepRequest, err)
	}
	for range ovsdbProbeMaxResponses {
		var resp ovsdbResponse
		if err := dec.Decode(&resp); err != nil {
			return probeErr(ProtocolNameOpenVSwitch, stepResponse, err)
		}
		if resp.Method != "" { // a request from the server, not our reply
			continue
		}
		var gotID string
		_ = json.Unmarshal(resp.ID, &gotID)
		if gotID != id {
			continue
		}
		if len(resp.Error) > 0 && resp.Error.Kind() != jsontext.KindNull {
			return fmt.Errorf("ovsdb %s error: %s", method, resp.Error)
		}
		if len(resp.Result) > 0 {
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return probeErr(ProtocolNameOpenVSwitch, stepOpenvSwitchDecodeResult, err)
			}
		}
		return nil
	}
	return errors.New("no matching ovsdb response")
}

// ovsdbVersion reads ovs_version from the Open_vSwitch table via a transact
// select. A missing row, operation error or malformed optional value means the
// database is not readable enough to satisfy the health check.
func ovsdbVersion(enc *json.Encoder, dec *json.Decoder) (string, error) {
	params := []any{ovsdbDatabaseOpenVSwitch, map[string]any{
		ovsdbFieldOp:      ovsdbOpSelect,
		ovsdbFieldTable:   ovsdbTableOpenVSwitch,
		ovsdbFieldWhere:   []any{},
		ovsdbFieldColumns: []string{ovsdbColumnVersion},
	}}
	var result []struct {
		Error   string `json:"error"`
		Details string `json:"details"`
		Rows    []struct {
			OvsVersion jsontext.Value `json:"ovs_version"`
		} `json:"rows"`
	}
	if err := ovsdbCall(enc, dec, ovsdbIDTransact, ovsdbMethodTransact, params, &result); err != nil {
		return "", err
	}
	if len(result) == 0 {
		return "", errors.New("ovsdb transact returned no operation result")
	}
	operation := result[ovsdbFirstResultIndex]
	if operation.Error != "" {
		detail := operation.Error
		if operation.Details != "" {
			detail += ": " + operation.Details
		}
		return "", fmt.Errorf("ovsdb transact operation failed: %s", detail)
	}
	if len(operation.Rows) == 0 {
		return "", errors.New("ovsdb Open_vSwitch table did not return its root row")
	}
	version, err := decodeOVSDBOptionalString(operation.Rows[ovsdbFirstRowIndex].OvsVersion)
	if err != nil {
		return "", fmt.Errorf("decode ovsdb ovs_version: %w", err)
	}
	return version, nil
}

// RFC 7047 allows an optional string as an atom or a set of zero or one
// strings. JSON null decodes into a Go string without error but is neither.
func decodeOVSDBOptionalString(raw jsontext.Value) (string, error) {
	const invalid = "expected a string or an OVSDB set of zero or one strings"
	if raw.Kind() == jsontext.KindBeginArray {
		var set []jsontext.Value
		var tag string
		if json.Unmarshal(raw, &set) != nil || len(set) != 2 || json.Unmarshal(set[0], &tag) != nil || tag != "set" {
			return "", errors.New(invalid)
		}
		var values []jsontext.Value
		if set[1].Kind() != jsontext.KindBeginArray || json.Unmarshal(set[1], &values) != nil || len(values) > 1 {
			return "", errors.New(invalid)
		}
		if len(values) == 0 {
			return "", nil
		}
		raw = values[0]
	}
	var value string
	if raw.Kind() != jsontext.KindString || json.Unmarshal(raw, &value) != nil {
		return "", errors.New(invalid)
	}
	return value, nil
}
