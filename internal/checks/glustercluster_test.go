package checks

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"sermo/internal/execx"
	"sermo/internal/execx/execxtest"
)

func glusterXML(body string) execx.Result {
	return execx.Result{ExitCode: glusterCLIExitSuccess, Stdout: "<cliOutput><opRet>0</opRet>" + body + "</cliOutput>"}
}

func glusterClusterResults() map[string]execx.Result {
	return map[string]execx.Result{
		"gluster --mode=script --xml peer status": glusterXML(`
<peerStatus><peer><hostname>node3</hostname><connected>1</connected><state>3</state><stateStr>Peer in Cluster</stateStr></peer></peerStatus>`),
		"gluster --mode=script --xml volume info": glusterXML(`
<volInfo><volumes><volume><name>images</name><status>1</status><statusStr>Started</statusStr><brickCount>2</brickCount></volume></volumes></volInfo>`),
		"gluster --mode=script --xml volume status": glusterXML(`
<volStatus><volumes><volume><volName>images</volName>
  <node><hostname>node2</hostname><path>/bricks/images0</path><status>1</status></node>
  <node><hostname>node3</hostname><path>/bricks/images0</path><status>1</status></node>
  <node><hostname>Self-heal Daemon</hostname><path>node2</path><status>1</status></node>
</volume></volumes></volStatus>`),
		"gluster --mode=script --xml volume heal images info": glusterXML(`
<healInfo><bricks><brick><name>node2:/bricks/images0</name><status>Connected</status><numberOfEntries>0</numberOfEntries></brick></bricks></healInfo>`),
		"gluster --mode=script --xml volume heal images info split-brain": glusterXML(`
<healInfo><bricks><brick><name>node2:/bricks/images0</name><status>Connected</status><numberOfEntries>0</numberOfEntries></brick></bricks></healInfo>`),
	}
}

func glusterClusterExpectation() map[string]any {
	return map[string]any{
		CheckKeyPeers: []any{"node3"},
		CheckKeyVolumes: map[string]any{
			"images": map[string]any{
				CheckKeyBricks:               2,
				CheckKeySelfHeal:             true,
				CheckKeyMaxHealEntries:       0,
				CheckKeyMaxSplitBrainEntries: 0,
			},
		},
	}
}

func TestGlusterClusterCheckHealthy(t *testing.T) {
	runner := cliRunner(glusterClusterResults(), nil)
	peers, volumes, err := parseGlusterClusterConfig(glusterClusterExpectation())
	if err != nil {
		t.Fatal(err)
	}
	check := glusterClusterCheck{name: "cluster", timeout: time.Second, runner: runner, peers: peers, volumes: volumes}
	result := check.Run(context.Background())
	if !result.OK || result.Unavailable {
		t.Fatalf("healthy result = %+v", result)
	}
	if !runner.SawDeadline() {
		t.Fatal("gluster CLI commands did not receive the check deadline")
	}
	if got, want := len(runner.Lines()), 5; got != want {
		t.Fatalf("gluster CLI calls = %d, want %d: %v", got, want, runner.Lines())
	}
	for _, want := range []string{
		"gluster --mode=script --xml peer status",
		"gluster --mode=script --xml volume info",
		"gluster --mode=script --xml volume status",
		"gluster --mode=script --xml volume heal images info",
		"gluster --mode=script --xml volume heal images info split-brain",
	} {
		if !strings.Contains(strings.Join(runner.Lines(), "\n"), want) {
			t.Errorf("missing fixed read-only call %q in %v", want, runner.Lines())
		}
	}
	for key, want := range map[string]int{
		DataKeyGlusterPeersConnected:    1,
		DataKeyGlusterPeersExpected:     1,
		DataKeyGlusterVolumesStarted:    1,
		DataKeyGlusterVolumesExpected:   1,
		DataKeyGlusterBricksOnline:      2,
		DataKeyGlusterBricksExpected:    2,
		DataKeyGlusterSelfHealOnline:    1,
		DataKeyGlusterSelfHealTotal:     1,
		DataKeyGlusterHealEntries:       0,
		DataKeyGlusterSplitBrainEntries: 0,
	} {
		if got := result.Data[key]; got != want {
			t.Errorf("data[%s] = %v, want %d", key, got, want)
		}
	}
}

func TestGlusterClusterCheckReportsTopologyFailures(t *testing.T) {
	results := glusterClusterResults()
	results["gluster --mode=script --xml peer status"] = glusterXML(`
<peerStatus><peer><hostname>node3</hostname><connected>0</connected><state>2</state><stateStr>Peer Rejected</stateStr></peer></peerStatus>`)
	results["gluster --mode=script --xml volume info"] = glusterXML(`
<volInfo><volumes><volume><name>images</name><status>0</status><statusStr>Stopped</statusStr><brickCount>1</brickCount></volume></volumes></volInfo>`)
	results["gluster --mode=script --xml volume status"] = glusterXML(`
<volStatus><volumes><volume><volName>images</volName>
  <node><hostname>node2</hostname><path>/bricks/images0</path><status>0</status></node>
</volume></volumes></volStatus>`)
	refuseGlusterHeals(results, "Volume images is not started")
	runner := cliRunner(results, nil)
	peers, volumes, err := parseGlusterClusterConfig(glusterClusterExpectation())
	if err != nil {
		t.Fatal(err)
	}
	result := (glusterClusterCheck{name: "cluster", timeout: time.Second, runner: runner, peers: peers, volumes: volumes}).Run(context.Background())
	if result.OK || result.Unavailable {
		t.Fatalf("topology result = %+v, want healthy failure", result)
	}
	for _, want := range []string{"peer node3 is disconnected", "volume images is not started", "volume images has 1 bricks (want 2)", "brick node2:/bricks/images0 is offline", "has no self-heal daemon"} {
		if !strings.Contains(result.Message, want) {
			t.Errorf("message %q does not contain %q", result.Message, want)
		}
	}
	if issues, ok := result.Data[DataKeyGlusterIssues].([]string); !ok || len(issues) < 5 {
		t.Errorf("issue data = %#v, want topology details", result.Data[DataKeyGlusterIssues])
	}
}

// refuseGlusterHeals answers both heal views the way the CLI does for a volume
// it cannot query.
func refuseGlusterHeals(results map[string]execx.Result, reason string) {
	for _, line := range []string{
		"gluster --mode=script --xml volume heal images info",
		"gluster --mode=script --xml volume heal images info split-brain",
	} {
		results[line] = execx.Result{ExitCode: glusterCLIExitSuccess + 1, Stderr: reason}
	}
}

// A volume that does not exist has no heal state to ask for, and asking must
// not hide that it is absent or what the other queries already found.
func TestGlusterClusterCheckReportsAbsentVolume(t *testing.T) {
	results := glusterClusterResults()
	results["gluster --mode=script --xml volume info"] = glusterXML(`<volInfo><volumes></volumes></volInfo>`)
	results["gluster --mode=script --xml volume status"] = glusterXML(`<volStatus><volumes></volumes></volStatus>`)
	refuseGlusterHeals(results, "Volume images does not exist")
	peers, volumes, err := parseGlusterClusterConfig(glusterClusterExpectation())
	if err != nil {
		t.Fatal(err)
	}
	result := (glusterClusterCheck{name: "cluster", timeout: time.Second, runner: cliRunner(results, nil), peers: peers, volumes: volumes}).Run(context.Background())
	if result.OK || result.Unavailable || !strings.Contains(result.Message, "volume images is absent") {
		t.Fatalf("result = %+v, want the absent volume as a health failure", result)
	}
	if got := result.Data[DataKeyGlusterPeersConnected]; got != 1 {
		t.Errorf("peers connected = %v, want 1", got)
	}
}

// volume status lists the volume's feature daemons beside its bricks. Their
// path is the node name, not a brick directory: counting them inflated
// bricks_online and reported a stopped scrubber as an offline brick. A brick
// the report omits entirely (its peer dropped out) must still be missed.
func TestGlusterClusterCheckCountsOnlyBricks(t *testing.T) {
	cases := []struct {
		name       string
		nodes      string
		wantOK     bool
		wantOnline int
		wantIssue  string
	}{
		{
			name: "feature daemons are not bricks",
			nodes: `
  <node><hostname>node2</hostname><path>/bricks/images0</path><status>1</status></node>
  <node><hostname>node3</hostname><path>/bricks/images0</path><status>1</status></node>
  <node><hostname>Self-heal Daemon</hostname><path>node2</path><status>1</status></node>
  <node><hostname>Quota Daemon</hostname><path>node2</path><status>1</status></node>
  <node><hostname>Scrubber Daemon</hostname><path>localhost</path><status>0</status></node>
  <node><hostname>Bitrot Daemon</hostname><path>localhost</path><status>1</status></node>`,
			wantOK:     true,
			wantOnline: 2,
		},
		{
			name: "a brick missing from the report is an issue",
			nodes: `
  <node><hostname>node2</hostname><path>/bricks/images0</path><status>1</status></node>
  <node><hostname>Self-heal Daemon</hostname><path>node2</path><status>1</status></node>
  <node><hostname>Quota Daemon</hostname><path>node2</path><status>1</status></node>`,
			wantOnline: 1,
			wantIssue:  "volume images status reports 1 of 2 bricks",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			results := glusterClusterResults()
			results["gluster --mode=script --xml volume status"] = glusterXML(`
<volStatus><volumes><volume><volName>images</volName>` + tc.nodes + `
</volume></volumes></volStatus>`)
			peers, volumes, err := parseGlusterClusterConfig(glusterClusterExpectation())
			if err != nil {
				t.Fatal(err)
			}
			result := (glusterClusterCheck{name: "cluster", timeout: time.Second, runner: cliRunner(results, nil), peers: peers, volumes: volumes}).Run(context.Background())
			if result.OK != tc.wantOK || result.Unavailable {
				t.Fatalf("result = %+v, want OK=%v", result, tc.wantOK)
			}
			if got := result.Data[DataKeyGlusterBricksOnline]; got != tc.wantOnline {
				t.Errorf("bricks online = %v, want %d", got, tc.wantOnline)
			}
			if tc.wantIssue != "" && !strings.Contains(result.Message, tc.wantIssue) {
				t.Errorf("message %q does not contain %q", result.Message, tc.wantIssue)
			}
		})
	}
}

// Gluster writes "-" instead of a count for a brick that cannot answer. Parsed
// into an int field that failed the whole document's unmarshal, so a single
// unreachable brick took the entire check Unavailable — seen in production as
// `parse XML: strconv.ParseInt: parsing "-": invalid syntax`, roughly twice an
// hour. The brick must be reported and everything else still counted.
func TestGlusterClusterCheckReportsBrickWithoutHealCount(t *testing.T) {
	results := glusterClusterResults()
	results["gluster --mode=script --xml volume heal images info"] = glusterXML(`
<healInfo><bricks>
  <brick><name>node2:/bricks/images0</name><status>Connected</status><numberOfEntries>2</numberOfEntries></brick>
  <brick><name>node3:/bricks/images0</name><status>Transport endpoint is not connected</status><numberOfEntries>-</numberOfEntries></brick>
</bricks></healInfo>`)
	peers, volumes, err := parseGlusterClusterConfig(glusterClusterExpectation())
	if err != nil {
		t.Fatal(err)
	}
	check := glusterClusterCheck{
		name: "cluster", timeout: time.Second,
		runner:  cliRunner(results, nil),
		peers:   peers,
		volumes: volumes,
	}
	result := check.Run(context.Background())

	if result.Unavailable {
		t.Fatalf("one brick without a heal count must not make the whole check unavailable: %+v", result)
	}
	if result.OK {
		t.Fatalf("the brick that could not answer must be reported: %+v", result)
	}
	if !strings.Contains(result.Message, "node3:/bricks/images0") ||
		!strings.Contains(result.Message, "Transport endpoint is not connected") {
		t.Fatalf("message must name the brick and why it could not answer: %q", result.Message)
	}
	if got := result.Data[DataKeyGlusterHealEntries]; got != 2 {
		t.Fatalf("data[%s] = %v, want 2: the brick that did answer still counts", DataKeyGlusterHealEntries, got)
	}
}

func TestGlusterClusterCheckCommandFailureIsUnavailable(t *testing.T) {
	runner := cliRunner(map[string]execx.Result{}, errors.New("gluster binary not found"))
	result := (glusterClusterCheck{name: "cluster", timeout: time.Second, runner: runner, peers: []string{"node3"}}).Run(context.Background())
	if result.OK || !result.Unavailable || !strings.Contains(result.Message, "gluster binary not found") {
		t.Fatalf("command failure = %+v", result)
	}
}

// budgetRunner records how long the context gives a command to finish.
type budgetRunner struct{ budget time.Duration }

func (r *budgetRunner) Run(ctx context.Context, _ string, _ ...string) (execx.Result, error) {
	if deadline, ok := ctx.Deadline(); ok {
		r.budget = time.Until(deadline)
	}
	return execx.Result{ExitCode: glusterCLIExitSuccess + 1}, nil
}

// One run is several commands in series, so the engine default that bounds a
// single probe is too short; an explicit timeout stays the operator's. The
// shared budget wraps every daemon check, so the raised deadline has to reach
// the command through it.
func TestGlusterClusterTimeoutCoversTheWholeSequence(t *testing.T) {
	entry := func(extra map[string]any) map[string]any {
		out := map[string]any{CheckKeyType: CheckTypeGlusterCluster, CheckKeyPeers: []any{"peer"}}
		maps.Copy(out, extra)
		return out
	}
	for _, tc := range []struct {
		name     string
		inherit  time.Duration
		entry    map[string]any
		expected time.Duration
	}{
		{"default raised", 10 * time.Second, entry(nil), glusterClusterTimeout},
		{"longer engine default kept", time.Minute, entry(nil), time.Minute},
		{"declared timeout kept", 5 * time.Second, entry(map[string]any{CheckKeyTimeout: "5s"}), 5 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &budgetRunner{}
			built, issues := BuildWithIssues(map[string]any{"cluster": tc.entry},
				Deps{Limiter: NewLimiter(1), DefaultTimeout: tc.inherit, Runner: runner})
			if len(issues) != 0 {
				t.Fatalf("issues = %v", issues)
			}
			Run(context.Background(), built, 0)
			if runner.budget > tc.expected || runner.budget < tc.expected-time.Second {
				t.Fatalf("command budget = %v, want %v", runner.budget, tc.expected)
			}
		})
	}
}

func TestBuildGlusterClusterCheckRejectsInvalidConfiguration(t *testing.T) {
	tests := []struct {
		name  string
		entry map[string]any
		want  string
	}{
		{name: "empty", entry: map[string]any{}, want: "requires peers and/or volumes"},
		{name: "unsafe volume", entry: map[string]any{CheckKeyVolumes: map[string]any{"bad/name": map[string]any{CheckKeyBricks: 1}}}, want: `volume name "bad/name" is unsafe`},
		{name: "bad heal limit", entry: map[string]any{CheckKeyVolumes: map[string]any{"images": map[string]any{CheckKeyBricks: 1, CheckKeyMaxHealEntries: -1}}}, want: "non-negative integer"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, warning := buildGlusterClusterCheck(base{name: "cluster", timeout: time.Second}, test.entry, &execxtest.Runner{})
			if !strings.Contains(warning, test.want) {
				t.Fatalf("warning = %q, want %q", warning, test.want)
			}
		})
	}
}

func TestGlusterClusterVolumeSchema(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		valid bool
	}{
		{name: "volume letters digits punctuation", value: "images_raid5.2026-08", valid: true},
		{name: "volume slash", value: "images/raid5", valid: false},
		{name: "volume empty", value: "", valid: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := isGlusterVolumeName(test.value); got != test.valid {
				t.Errorf("isGlusterVolumeName(%q) = %t, want %t", test.value, got, test.valid)
			}
		})
	}

	for _, test := range []struct {
		field string
		valid bool
	}{
		{field: CheckKeyBricks, valid: true},
		{field: CheckKeySelfHeal, valid: true},
		{field: CheckKeyMaxHealEntries, valid: true},
		{field: CheckKeyMaxSplitBrainEntries, valid: true},
		{field: "unexpected", valid: false},
	} {
		t.Run("field "+test.field, func(t *testing.T) {
			if got := isGlusterClusterVolumeField(test.field); got != test.valid {
				t.Errorf("isGlusterClusterVolumeField(%q) = %t, want %t", test.field, got, test.valid)
			}
		})
	}
}

func TestParseGlusterPeersNormalizesOnce(t *testing.T) {
	tests := []struct {
		name    string
		raw     any
		want    []string
		wantErr string
	}{
		{name: "sorts trimmed names", raw: []any{" node3", "node1 "}, want: []string{"node1", "node3"}},
		{name: "duplicates after trimming", raw: []any{"node3", " node3 "}, wantErr: "duplicate"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			peers, err := parseGlusterPeers(test.raw)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("parseGlusterPeers(%#v) error = %v, want %q", test.raw, err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(peers, test.want) {
				t.Errorf("parseGlusterPeers(%#v) = %v, want %v", test.raw, peers, test.want)
			}
		})
	}
}

func TestGlusterClusterDisconnectedPeerAliases(t *testing.T) {
	for _, configured := range []string{"node3", "node3.internal", "missing"} {
		t.Run(configured, func(t *testing.T) {
			results := glusterClusterResults()
			results["gluster --mode=script --xml peer status"] = glusterXML(`
<peerStatus><peer><hostname>node3</hostname><hostnames><hostname>node3.internal</hostname></hostnames><connected>0</connected><state>3</state></peer></peerStatus>`)
			check := glusterClusterCheck{name: "cluster", timeout: time.Second, runner: cliRunner(results, nil), peers: []string{configured}}
			result := check.Run(t.Context())
			want := []string{"peer node3 is disconnected"}
			if configured == "missing" {
				want = append([]string{"peer missing is absent"}, want...)
			}
			issues, ok := result.Data[DataKeyGlusterIssues].([]string)
			if result.OK || result.Unavailable || !ok || !slices.Equal(issues, want) {
				t.Fatalf("result = %+v, want issues %v", result, want)
			}
			if result.Data[DataKeyGlusterPeersConnected] != 0 {
				t.Fatalf("disconnected peer counted as connected: %+v", result.Data)
			}
		})
	}
}
