package conn

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
)

// influxdbProtocol probes an InfluxDB server via its HTTP API. It GETs /health
// (InfluxDB 2.x and 1.8+) and verifies a JSON `status` of "pass" — reporting the
// server `version` — falling back to /ping (all versions), which answers 204 with
// the version in the `X-Influxdb-Version` header. Default port 8086. `tls` selects
// https (the API is plain HTTP by default). No auth — the health/ping endpoints
// are unauthenticated.
type influxdbProtocol struct{}

func (influxdbProtocol) Name() string       { return ProtocolNameInfluxDB }
func (influxdbProtocol) DefaultPort() int   { return defaultPortInfluxDB }
func (influxdbProtocol) RequiresUser() bool { return false }

const (
	influxHeaderVersion  = "X-Influxdb-Version"
	influxHealthEndpoint = "/health"
	influxHealthPass     = "pass"
	influxPingEndpoint   = "/ping"
)

func (influxdbProtocol) Probe(ctx context.Context, cfg Config) (Result, error) {
	client, base := livenessProbeBase(cfg)

	// /health (v2 / v1.8+) carries a status and version; when the endpoint is
	// absent (older v1) the request is not "handled" and we fall back to /ping.
	if res, handled, err := influxHealth(ctx, client, base); handled {
		return res, err
	}
	return influxPing(ctx, client, base)
}

// InfluxClient builds an HTTP client and base URL for an InfluxDB server from cfg
// (host/port/tls — https when tls is set). Exported so the influxdb-query check
// reuses the same transport and addressing as the connection check.
func InfluxClient(cfg Config) (*http.Client, string) {
	return httpProbeBase(cfg)
}

// influxHealth queries /health. handled is true when the result is conclusive (a
// transport error, or a recognised InfluxDB health JSON); it is false only when
// the endpoint is missing/not InfluxDB, signalling a /ping fallback.
func influxHealth(ctx context.Context, client *http.Client, base string) (res Result, handled bool, err error) {
	var h struct {
		Name    string `json:"name"`
		Status  string `json:"status"`
		Version string `json:"version"`
		Message string `json:"message"`
	}
	resp, err := getHTTPProbe(ctx, client, base+influxHealthEndpoint, maxHTTPProbeBody, nil)
	if err != nil {
		return Result{}, true, err // server unreachable — conclusive
	}
	if !decodedJSON(resp.body, &h) || h.Status == "" {
		return Result{}, false, nil // not the InfluxDB health JSON — fall back to /ping
	}
	extra := map[string]string{ExtraKeyStatus: h.Status}
	if h.Version != "" {
		extra[ExtraKeyVersionString] = h.Version
	}
	if h.Status != influxHealthPass {
		return Result{}, true, fmt.Errorf("influxdb health status %q: %s", h.Status, h.Message)
	}
	return Result{Version: h.Version, Extra: extra}, true, nil
}

// influxPing queries /ping, the universal liveness endpoint; the version is in
// the X-Influxdb-Version response header.
func influxPing(ctx context.Context, client *http.Client, base string) (Result, error) {
	resp, err := getHTTPProbe(ctx, client, base+influxPingEndpoint, maxHTTPProbeShortBody, nil)
	if err != nil {
		return Result{}, err
	}
	if resp.status != http.StatusNoContent && resp.status != http.StatusOK {
		return Result{}, fmt.Errorf("influxdb: %s HTTP status %d", influxPingEndpoint, resp.status)
	}
	version := resp.header.Get(influxHeaderVersion)
	// InfluxDB names itself in the header or, in 3.x, in a JSON body. Another
	// web application on the port answers any path with a 200 page.
	if resp.status == http.StatusOK && version == "" && !json.Valid(resp.body) {
		return Result{}, fmt.Errorf("influxdb: %s did not answer as InfluxDB", influxPingEndpoint)
	}
	extra := map[string]string{}
	if version != "" {
		extra[ExtraKeyVersionString] = version
	}
	return Result{Version: version, Extra: extra}, nil
}
