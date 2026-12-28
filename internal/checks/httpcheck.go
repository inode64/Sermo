package checks

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"sermo/internal/httpx"
	"sermo/internal/netutil"
	"sermo/internal/units"
)

// httpCheck issues an HTTP request and asserts the response: the status code
// (expect), optionally the body via an operator comparison and JSON response
// matches at JSON paths (expectJSON). The request may carry custom headers and
// a raw or JSON body.
type httpCheck struct {
	base
	client           *http.Client
	url              string
	method           string
	headers          map[string]string
	body             []byte
	contentType      string // set when the body is JSON, unless headers override it
	expect           statusMatcher
	bodyAssertion    valueMatcher
	expectJSON       []jsonAssertion
	latencyAssertion valueMatcher

	// Certificate inspection (https only). certHost is non-empty when any cert_*
	// option is configured; certClient is then an InsecureSkipVerify client so
	// the leaf can be read even when expired or otherwise invalid.
	certHost   string
	certClient *http.Client
	certOpts   certOptions
	certEval   certEvaluator
	// certVerification consumes the observe-only verdict produced by the TLS
	// callback, avoiding a second chain build for the same handshake.
	certVerification *certVerification
}

// maxHTTPBody bounds how much of the response is read for body/JSON assertions.
const maxHTTPBody = units.BytesPerMiB

const httpStatusClassDivisor = 100

func (c *httpCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()
	start := run.start

	client := c.client
	if c.certHost != "" {
		client = c.certClient
	}
	// The HTTP/3 transport has no keep-alive switch: without this the QUIC
	// session outlives the probe and hides a target that stopped accepting.
	defer client.CloseIdleConnections()

	var body io.Reader
	if len(c.body) > 0 {
		body = bytes.NewReader(c.body)
	}
	req, err := http.NewRequestWithContext(ctx, c.method, c.url, body)
	if err != nil {
		return c.unavailableResult(fmt.Sprintf("build request: %v", err), start)
	}
	if c.contentType != "" {
		req.Header.Set(httpx.HeaderContentType, c.contentType)
	}
	for k, v := range c.headers {
		if strings.EqualFold(k, "Host") {
			req.Host = v
			continue
		}
		req.Header.Set(k, v)
	}

	resp, err := httpx.Do(client, req)
	elapsed := time.Since(start)
	if err != nil {
		return c.unavailableResult(fmt.Sprintf("%s %s: %v", c.method, netutil.RedactURL(c.url), netutil.URLErrorCause(err)), start)
	}
	defer func() { _ = resp.Body.Close() }()
	verifyError := c.consumeCertificateVerification(resp)

	if !c.expect.matches(resp.StatusCode) {
		return c.failure(resp, elapsed, fmt.Sprintf("status %d (want %s)", resp.StatusCode, c.expect), start)
	}
	if msg := c.latencyFailure(resp.StatusCode, elapsed); msg != "" {
		return c.failure(resp, elapsed, msg, start)
	}
	if c.bodyAssertion.op == "" && len(c.expectJSON) == 0 {
		return c.success(resp, elapsed, verifyError, start)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBody+1))
	if err != nil {
		return c.unavailableResult(fmt.Sprintf("read response body: %v", err), start)
	}
	if msg := c.bodyFailure(resp.StatusCode, data[:min(len(data), maxHTTPBody)]); msg != "" {
		return c.failure(resp, elapsed, msg, start)
	}
	if len(c.expectJSON) > 0 && len(data) > maxHTTPBody {
		return c.unavailableResult(fmt.Sprintf("status %d; read JSON response: larger than %s", resp.StatusCode, HumanizeSignedBytes(maxHTTPBody)), start)
	}
	if msg := c.jsonFailure(resp.StatusCode, data); msg != "" {
		return c.failure(resp, elapsed, msg, start)
	}
	return c.success(resp, elapsed, verifyError, start)
}

// failure builds the result of an answer that broke an assertion, with the
// fields a summary may name.
func (c *httpCheck) failure(resp *http.Response, elapsed time.Duration, msg string, start time.Time) Result {
	res := c.result(false, msg, start)
	res.Data = map[string]any{DataKeyStatus: resp.StatusCode, DataKeyLatencyMS: elapsed.Milliseconds(), DataKeyProtocol: resp.Proto}
	return res
}

// latencyFailure reports why the optional latency assertion failed.
func (c *httpCheck) latencyFailure(status int, elapsed time.Duration) string {
	if c.latencyAssertion.op == "" {
		return ""
	}
	ms := strconv.FormatInt(elapsed.Milliseconds(), numericBaseDecimal)
	ok, err := c.latencyAssertion.compare(ms)
	if err != nil {
		return fmt.Sprintf("latency: %v", err)
	}
	if !ok {
		return fmt.Sprintf("status %d; latency %sms not %s %s", status, ms, c.latencyAssertion.op, c.latencyAssertion.value)
	}
	return ""
}

// bodyFailure reports why the optional body assertion failed.
func (c *httpCheck) bodyFailure(status int, data []byte) string {
	if c.bodyAssertion.op == "" {
		return ""
	}
	ok, err := c.bodyAssertion.compare(strings.TrimSpace(string(data)))
	if err != nil {
		return fmt.Sprintf("status %d; body: %v", status, err)
	}
	if !ok {
		return fmt.Sprintf("status %d; body %s %q not satisfied", status, c.bodyAssertion.op, c.bodyAssertion.value)
	}
	return ""
}

// jsonFailure reports why an optional JSON assertion failed.
func (c *httpCheck) jsonFailure(status int, data []byte) string {
	if len(c.expectJSON) == 0 {
		return ""
	}
	var doc any
	if err := json.Unmarshal(data, &doc); err != nil {
		return fmt.Sprintf("status %d; response is not JSON", status)
	}
	if detail := jsonAssertionFailure(doc, c.expectJSON); detail != "" {
		return fmt.Sprintf("status %d; %s", status, detail)
	}
	return ""
}

func (c *httpCheck) consumeCertificateVerification(resp *http.Response) string {
	if c.certHost == "" || !c.certOpts.verify || resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		return ""
	}
	connection := *resp.TLS
	// IP literals have no SNI. Use the final request host for verification,
	// including after a redirect, rather than the original check URL.
	connection.ServerName = c.certHost
	if resp.Request != nil && resp.Request.URL != nil {
		connection.ServerName = resp.Request.URL.Hostname()
	}
	return c.certVerification.consume(connection)
}

// success builds the result for a request whose HTTP assertions all passed,
// folding in certificate inspection when configured (https only). A certificate
// problem turns the otherwise-passing check into a failure, keeping the http
// check's pass/fail semantics (OK==true means healthy).
func (c *httpCheck) success(resp *http.Response, elapsed time.Duration, verifyError string, start time.Time) Result {
	statusMsg := fmt.Sprintf("status %d", resp.StatusCode)
	if c.certHost != "" && (resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0) {
		return c.failure(resp, elapsed, statusMsg+"; certificate inspection requires a TLS response", start)
	}
	if c.certHost == "" {
		res := c.result(true, statusMsg, start)
		res.Data = map[string]any{DataKeyStatus: resp.StatusCode, DataKeyLatencyMS: elapsed.Milliseconds(), DataKeyProtocol: resp.Proto, DataKeySummary: fmt.Sprintf("HTTP %d", resp.StatusCode)}
		return res
	}
	leaf := resp.TLS.PeerCertificates[0]
	s := certSampleFromCert(leaf)
	s.VerifyError = verifyError
	problems, daysLeft, hasExpiry, grade := c.certEval.evaluate(s, c.certOpts, time.Now())
	ok := len(problems) == 0
	msg := statusMsg
	if !ok {
		msg = c.certHost + ": " + strings.Join(problems, "; ")
	}
	res := gradeCert(c.result(ok, msg, start), c.severity, c.certOpts, grade, daysLeft, hasExpiry)
	data := certData(c.certHost, c.certHost, "", s, daysLeft, hasExpiry)
	data[DataKeyStatus], data[DataKeyLatencyMS], data[DataKeyProtocol] = resp.StatusCode, elapsed.Milliseconds(), resp.Proto
	res.Data = data
	return res
}

// statusMatcher matches an HTTP status against exact codes and/or classes (the
// leading digit of an Nxx pattern), or — when op is set — an operator comparison
// against value (e.g. op "<" value "500").
type statusMatcher struct {
	codes   []int
	classes []int
	valueMatcher
}

func (m statusMatcher) matches(code int) bool {
	if m.op != "" {
		ok, _ := m.compare(strconv.Itoa(code))
		return ok
	}
	return slices.Contains(m.codes, code) || slices.Contains(m.classes, code/httpStatusClassDivisor)
}

func (m statusMatcher) String() string {
	if m.op != "" {
		return m.op + " " + m.value
	}
	parts := make([]string, 0, len(m.codes)+len(m.classes))
	for _, c := range m.codes {
		parts = append(parts, strconv.Itoa(c))
	}
	for _, cl := range m.classes {
		parts = append(parts, strconv.Itoa(cl)+"xx")
	}
	return strings.Join(parts, ",")
}
