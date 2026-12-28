package checks

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"sermo/internal/cfgval"
	"sermo/internal/execx"
	"sermo/internal/strutil"
)

const (
	glusterCommand         = "gluster"
	glusterModeScriptFlag  = "--mode=script"
	glusterXMLFlag         = "--xml"
	glusterPeerInCluster   = "Peer in Cluster"
	glusterVolumeStarted   = "Started"
	glusterSelfHealDaemon  = "Self-heal Daemon"
	glusterCLIExitSuccess  = 0
	glusterStatusOnline    = 1
	glusterPeerStateMember = 3
)

// glusterClusterCheck queries the local Gluster CLI's XML output. The CLI owns
// the authenticated management RPC, while this check only invokes its read-only
// status commands with a bounded context.
type glusterClusterCheck struct {
	base
	runner  execx.Runner
	peers   []string
	volumes map[string]glusterVolumeExpectation
}

type glusterVolumeExpectation struct {
	bricks               int
	selfHeal             bool
	maxHealEntries       *int
	maxSplitBrainEntries *int
}

type glusterCLIOutput struct {
	OpRet    string                   `xml:"opRet"`
	OpErrstr string                   `xml:"opErrstr"`
	Peers    []glusterPeerXML         `xml:"peerStatus>peer"`
	Volumes  []glusterVolumeXML       `xml:"volInfo>volumes>volume"`
	Status   []glusterVolumeStatusXML `xml:"volStatus>volumes>volume"`
	Heals    []glusterHealBrickXML    `xml:"healInfo>bricks>brick"`
}

type glusterPeerXML struct {
	Hostname  string   `xml:"hostname"`
	Hostnames []string `xml:"hostnames>hostname"`
	Connected int      `xml:"connected"`
	State     int      `xml:"state"`
	StateStr  string   `xml:"stateStr"`
}

type glusterVolumeXML struct {
	Name       string `xml:"name"`
	Status     int    `xml:"status"`
	StatusStr  string `xml:"statusStr"`
	BrickCount int    `xml:"brickCount"`
}

type glusterVolumeStatusXML struct {
	Name  string                 `xml:"volName"`
	Nodes []glusterVolumeNodeXML `xml:"node"`
}

type glusterVolumeNodeXML struct {
	Hostname string `xml:"hostname"`
	Path     string `xml:"path"`
	Status   int    `xml:"status"`
}

type glusterHealBrickXML struct {
	Name   string `xml:"name"`
	Status string `xml:"status"`
	// NumberOfEntries stays a string on purpose. Gluster writes "-" instead of a
	// count for a brick that cannot answer — a disconnected one, typically — and
	// an int field fails the whole document's unmarshal on it, which would take
	// the entire check Unavailable over a single unreachable brick.
	NumberOfEntries string `xml:"numberOfEntries"`
}

func (c glusterClusterCheck) Run(ctx context.Context) Result {
	ctx, run := c.begin(ctx)
	defer run.close()

	peers, err := c.command(ctx, "peer", "status")
	if err != nil {
		return c.unavailableResult("gluster_cluster: "+err.Error(), run.start)
	}
	volumes, err := c.command(ctx, "volume", "info")
	if err != nil {
		return c.unavailableResult("gluster_cluster: "+err.Error(), run.start)
	}
	statuses, err := c.command(ctx, "volume", "status")
	if err != nil {
		return c.unavailableResult("gluster_cluster: "+err.Error(), run.start)
	}

	observation := glusterClusterObservation{expectedPeers: len(c.peers), expectedVolumes: len(c.volumes)}
	c.evaluatePeers(peers.Peers, &observation)
	c.evaluateVolumes(volumes.Volumes, statuses.Status, &observation)
	if err := c.evaluateHeals(ctx, &observation); err != nil {
		return c.unavailableResult("gluster_cluster: "+err.Error(), run.start)
	}
	return c.resultFor(observation, run.start)
}

type glusterClusterObservation struct {
	expectedPeers, connectedPeers  int
	expectedVolumes                int
	expectedBricks, onlineBricks   int
	selfHealOnline, selfHealTotal  int
	healEntries, splitBrainEntries int
	startedVolumes                 []string
	disconnectedPeers, issues      []string
}

func (c glusterClusterCheck) evaluatePeers(peers []glusterPeerXML, observation *glusterClusterObservation) {
	byName := make(map[string]glusterPeerXML, len(peers))
	for _, peer := range peers {
		for _, name := range peer.names() {
			byName[name] = peer
		}
		if !peer.healthy() {
			observation.disconnectedPeers = append(observation.disconnectedPeers, peer.label())
		}
	}
	for _, name := range c.peers {
		peer, present := byName[name]
		if !present {
			observation.issues = append(observation.issues, "peer "+name+" is absent")
			continue
		}
		if peer.healthy() {
			observation.connectedPeers++
		}
	}
	for _, name := range observation.disconnectedPeers {
		observation.issues = append(observation.issues, "peer "+name+" is disconnected")
	}
}

func (c glusterClusterCheck) evaluateVolumes(volumes []glusterVolumeXML, statuses []glusterVolumeStatusXML, observation *glusterClusterObservation) {
	byName := make(map[string]glusterVolumeXML, len(volumes))
	for _, volume := range volumes {
		byName[volume.Name] = volume
	}
	statusByName := make(map[string]glusterVolumeStatusXML, len(statuses))
	for _, status := range statuses {
		statusByName[status.Name] = status
	}
	for _, name := range slices.Sorted(maps.Keys(c.volumes)) {
		expectation := c.volumes[name]
		observation.expectedBricks += expectation.bricks
		volume, present := byName[name]
		if !present {
			observation.issues = append(observation.issues, "volume "+name+" is absent")
			continue
		}
		if volume.started() {
			observation.startedVolumes = append(observation.startedVolumes, name)
		} else {
			observation.issues = append(observation.issues, "volume "+name+" is not started")
		}
		if volume.BrickCount != expectation.bricks {
			observation.issues = append(observation.issues, fmt.Sprintf("volume %s has %d bricks (want %d)", name, volume.BrickCount, expectation.bricks))
		}
		status, present := statusByName[name]
		if !present {
			observation.issues = append(observation.issues, "volume "+name+" has no runtime status")
			continue
		}
		evaluateGlusterVolumeStatus(name, expectation, status.Nodes, observation)
	}
}

func evaluateGlusterVolumeStatus(name string, expectation glusterVolumeExpectation, nodes []glusterVolumeNodeXML, observation *glusterClusterObservation) {
	selfHealFound := false
	reportedBricks := 0
	for _, node := range nodes {
		if node.Hostname == glusterSelfHealDaemon {
			selfHealFound = true
			observation.selfHealTotal++
			if node.Status != glusterStatusOnline {
				observation.issues = append(observation.issues, "volume "+name+" self-heal daemon is offline")
			} else {
				observation.selfHealOnline++
			}
			continue
		}
		// Only a brick has a directory path. The volume's other daemons (quota,
		// bitrot, scrubber, snapshot, NFS) carry the node name there, and are
		// neither bricks to count nor bricks to report offline.
		if !strings.HasPrefix(node.Path, "/") {
			continue
		}
		reportedBricks++
		if node.Status != glusterStatusOnline {
			observation.issues = append(observation.issues, "volume "+name+" brick "+node.label()+" is offline")
			continue
		}
		observation.onlineBricks++
	}
	// A brick on a peer that dropped out is omitted from the report rather than
	// listed offline, so only the count can show it is gone.
	if reportedBricks < expectation.bricks {
		observation.issues = append(observation.issues, fmt.Sprintf("volume %s status reports %d of %d bricks", name, reportedBricks, expectation.bricks))
	}
	if expectation.selfHeal && !selfHealFound {
		observation.issues = append(observation.issues, "volume "+name+" has no self-heal daemon")
	}
}

// healQuery is one of the two heal views the check reads per volume. They differ
// only in the CLI subcommand, the limit they honour, the total they feed and the
// noun they report — everything else, including how a brick that gave no count is
// surfaced, has to stay identical between them.
type healQuery struct {
	args  []string
	limit *int
	total *int
	noun  string
}

// evaluateHeals asks only the started volumes: the CLI refuses the query for any
// other, and that error would replace the issue already recorded for it.
func (c glusterClusterCheck) evaluateHeals(ctx context.Context, observation *glusterClusterObservation) error {
	for _, name := range observation.startedVolumes {
		expectation := c.volumes[name]
		for _, query := range []healQuery{
			{args: []string{"info"}, limit: expectation.maxHealEntries, total: &observation.healEntries, noun: "pending self-heal entries"},
			{args: []string{"info", "split-brain"}, limit: expectation.maxSplitBrainEntries, total: &observation.splitBrainEntries, noun: "split-brain entries"},
		} {
			if err := c.evaluateHealQuery(ctx, name, query, observation); err != nil {
				return err
			}
		}
	}
	return nil
}

// evaluateHealQuery runs one heal view for one volume, folding its entries into
// the observation's total and reporting both the bricks that gave no count and a
// breach of the configured limit. A volume that declares no limit is not queried.
func (c glusterClusterCheck) evaluateHealQuery(ctx context.Context, volume string, query healQuery, observation *glusterClusterObservation) error {
	if query.limit == nil {
		return nil
	}
	out, err := c.command(ctx, append([]string{"volume", "heal", volume}, query.args...)...)
	if err != nil {
		return err
	}
	entries, unreported := glusterHealEntries(out.Heals)
	*query.total += entries
	observation.issues = append(observation.issues, glusterUnreportedHealIssues(volume, unreported)...)
	if entries > *query.limit {
		observation.issues = append(observation.issues, fmt.Sprintf("volume %s has %d %s (limit %d)", volume, entries, query.noun, *query.limit))
	}
	return nil
}

// glusterHealEntries totals the heal entries a heal-info document reports and
// names the bricks that could not report one. Gluster writes "-" for those,
// which is a fact about that brick — not a reason to discard the peer, volume,
// brick and self-heal state the check already collected.
func glusterHealEntries(bricks []glusterHealBrickXML) (entries int, unreported []string) {
	for _, brick := range bricks {
		count, err := strconv.Atoi(strings.TrimSpace(brick.NumberOfEntries))
		if err != nil {
			unreported = append(unreported, glusterHealBrickLabel(brick))
			continue
		}
		entries += count
	}
	return entries, unreported
}

// glusterUnreportedHealIssues turns the bricks that gave no heal count into one
// issue each. Both heal queries share the phrasing, and identical strings are
// deduplicated later, so a brick silent in both queries is reported once.
func glusterUnreportedHealIssues(volume string, unreported []string) []string {
	issues := make([]string, 0, len(unreported))
	for _, brick := range unreported {
		issues = append(issues, "volume "+volume+" brick "+brick+" reported no heal count")
	}
	return issues
}

// glusterHealBrickLabel names one brick for an issue message, carrying the
// status Gluster gave for it when there is one — that status is usually the
// reason the count is missing.
func glusterHealBrickLabel(brick glusterHealBrickXML) string {
	name := strings.TrimSpace(brick.Name)
	if name == "" {
		name = "(unnamed brick)"
	}
	if status := strings.TrimSpace(brick.Status); status != "" {
		return name + " (" + status + ")"
	}
	return name
}

func (c glusterClusterCheck) resultFor(observation glusterClusterObservation, start time.Time) Result {
	issues := strutil.SortedUnique(observation.issues)
	r := c.result(len(issues) == 0, "gluster cluster healthy", start)
	if len(issues) > 0 {
		r.Message = "gluster cluster: " + strings.Join(issues, "; ")
	}
	r.Data = map[string]any{
		DataKeyGlusterPeersConnected:    observation.connectedPeers,
		DataKeyGlusterPeersExpected:     observation.expectedPeers,
		DataKeyGlusterVolumesStarted:    len(observation.startedVolumes),
		DataKeyGlusterVolumesExpected:   observation.expectedVolumes,
		DataKeyGlusterBricksOnline:      observation.onlineBricks,
		DataKeyGlusterBricksExpected:    observation.expectedBricks,
		DataKeyGlusterSelfHealOnline:    observation.selfHealOnline,
		DataKeyGlusterSelfHealTotal:     observation.selfHealTotal,
		DataKeyGlusterHealEntries:       observation.healEntries,
		DataKeyGlusterSplitBrainEntries: observation.splitBrainEntries,
	}
	if len(observation.disconnectedPeers) > 0 {
		r.Data[DataKeyGlusterPeersDisconnected] = strutil.SortedUnique(observation.disconnectedPeers)
	}
	if len(issues) > 0 {
		r.Data[DataKeyGlusterIssues] = issues
	}
	return r
}

func (c glusterClusterCheck) command(ctx context.Context, args ...string) (glusterCLIOutput, error) {
	argv := append([]string{glusterModeScriptFlag, glusterXMLFlag}, args...)
	stdout, err := runReadOnlyCommand(ctx, c.runner, glusterCommand, c.timeout, strings.Join(args, " "), argv...)
	if err != nil {
		return glusterCLIOutput{}, err
	}
	var response glusterCLIOutput
	if err := xml.Unmarshal([]byte(stdout), &response); err != nil {
		return glusterCLIOutput{}, fmt.Errorf("%s: parse XML: %w", strings.Join(args, " "), err)
	}
	return response, response.validate(args)
}

func (response glusterCLIOutput) validate(args []string) error {
	opRet := strings.TrimSpace(response.OpRet)
	if opRet == "" {
		return fmt.Errorf("%s: XML response has no opRet", strings.Join(args, " "))
	}
	code, err := strconv.Atoi(opRet)
	if err != nil {
		return fmt.Errorf("%s: XML response has invalid opRet %q", strings.Join(args, " "), opRet)
	}
	if code == glusterCLIExitSuccess {
		return nil
	}
	detail := strings.TrimSpace(response.OpErrstr)
	if detail == "" {
		detail = "no diagnostic output"
	}
	return fmt.Errorf("%s: gluster error %d: %s", strings.Join(args, " "), code, detail)
}

func (peer glusterPeerXML) healthy() bool {
	return peer.Connected == glusterStatusOnline && (peer.State == glusterPeerStateMember || strings.EqualFold(strings.TrimSpace(peer.StateStr), glusterPeerInCluster))
}

func (peer glusterPeerXML) names() []string {
	return strutil.SortedUnique(append([]string{peer.Hostname}, peer.Hostnames...))
}

func (peer glusterPeerXML) label() string {
	if name := strings.TrimSpace(peer.Hostname); name != "" {
		return name
	}
	for _, name := range peer.Hostnames {
		if name = strings.TrimSpace(name); name != "" {
			return name
		}
	}
	return "unknown"
}

func (volume glusterVolumeXML) started() bool {
	return volume.Status == glusterStatusOnline || strings.EqualFold(strings.TrimSpace(volume.StatusStr), glusterVolumeStarted)
}

func (node glusterVolumeNodeXML) label() string {
	if node.Path == "" {
		return node.Hostname
	}
	return node.Hostname + ":" + node.Path
}

// ValidateGlusterClusterCheck applies the builder's grammar of the expected peers
// and volumes.
func ValidateGlusterClusterCheck(entry map[string]any) error {
	_, _, err := parseGlusterClusterConfig(entry)
	return err
}

func parseGlusterClusterConfig(entry map[string]any) ([]string, map[string]glusterVolumeExpectation, error) {
	peers, peersErr := parseGlusterPeers(entry[CheckKeyPeers])
	volumes, volumesErr := parseGlusterVolumes(entry[CheckKeyVolumes])
	if err := errors.Join(peersErr, volumesErr); err != nil {
		return nil, nil, err
	}
	if len(peers) == 0 && len(volumes) == 0 {
		return nil, nil, errors.New("requires peers and/or volumes")
	}
	return peers, volumes, nil
}

func parseGlusterPeers(raw any) ([]string, error) {
	if raw == nil {
		return []string{}, nil
	}
	peers, err := cfgval.StrictStringArray(raw)
	if err != nil || len(peers) == 0 {
		return nil, errors.New("peers must be a non-empty list of names")
	}
	for i := range peers {
		peers[i] = strings.TrimSpace(peers[i])
		if peers[i] == "" {
			return nil, errors.New("peers must not contain empty names")
		}
	}
	slices.Sort(peers)
	for i := 1; i < len(peers); i++ {
		if peers[i] == peers[i-1] {
			return nil, fmt.Errorf("peers must not contain duplicate name %q", peers[i])
		}
	}
	return peers, nil
}

func parseGlusterVolumes(raw any) (map[string]glusterVolumeExpectation, error) {
	if raw == nil {
		return map[string]glusterVolumeExpectation{}, nil
	}
	entries, ok := raw.(map[string]any)
	if !ok || len(entries) == 0 {
		return nil, errors.New("volumes must be a non-empty mapping")
	}
	volumes := make(map[string]glusterVolumeExpectation, len(entries))
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		if !isGlusterVolumeName(name) {
			errs = append(errs, fmt.Errorf("volumes volume name %q is unsafe", name))
		}
		expectation, err := parseGlusterVolume("volumes."+name, entries[name])
		errs = append(errs, err)
		volumes[name] = expectation
	}
	return volumes, errors.Join(errs...)
}

func parseGlusterVolume(path string, raw any) (glusterVolumeExpectation, error) {
	entry, ok := raw.(map[string]any)
	if !ok {
		return glusterVolumeExpectation{}, fmt.Errorf("%s must be a mapping", path)
	}
	var errs []error
	for _, key := range slices.Sorted(maps.Keys(entry)) {
		if !isGlusterClusterVolumeField(key) {
			errs = append(errs, fmt.Errorf("%s.%s is not supported", path, key))
		}
	}
	bricks, ok := cfgval.Int(entry[CheckKeyBricks])
	if !ok || bricks <= 0 {
		errs = append(errs, fmt.Errorf("%s.bricks is required and must be a positive integer", path))
	}
	selfHeal, isBool := entry[CheckKeySelfHeal].(bool)
	if _, present := entry[CheckKeySelfHeal]; present && !isBool {
		errs = append(errs, fmt.Errorf("%s.self_heal must be a boolean", path))
	}
	maxHealEntries, healErr := parseGlusterLimit(path, CheckKeyMaxHealEntries, entry)
	maxSplitBrainEntries, splitBrainErr := parseGlusterLimit(path, CheckKeyMaxSplitBrainEntries, entry)
	errs = append(errs, healErr, splitBrainErr)
	return glusterVolumeExpectation{
		bricks: bricks, selfHeal: selfHeal, maxHealEntries: maxHealEntries, maxSplitBrainEntries: maxSplitBrainEntries,
	}, errors.Join(errs...)
}

func isGlusterClusterVolumeField(key string) bool {
	switch key {
	case CheckKeyBricks, CheckKeySelfHeal, CheckKeyMaxHealEntries, CheckKeyMaxSplitBrainEntries:
		return true
	default:
		return false
	}
}

// parseGlusterLimit reads an optional limit; nil means that the entry sets none.
func parseGlusterLimit(path, key string, entry map[string]any) (limit *int, err error) {
	if raw, present := entry[key]; present {
		n, ok := cfgval.Int(raw)
		if !ok || n < 0 {
			return nil, fmt.Errorf("%s.%s must be a non-negative integer", path, key)
		}
		limit = &n
	}
	return limit, nil
}

// isGlusterVolumeName reports whether name is safe to pass as one argv element
// to the local Gluster CLI.
func isGlusterVolumeName(name string) bool {
	if name == "" {
		return false
	}
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}
