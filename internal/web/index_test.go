package web

import (
	"os"
	"strings"
	"testing"

	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// The dashboard markup is generated from internal/web/src by `make web` and
// committed as index.html (esbuild minifies the JS/CSS, so asserting on JS
// function names or formatted CSS is meaningless). These tests parse the
// generated document structurally instead: they pin the server contract
// (placeholders, the single nonce'd <style>/<script>), CSP hygiene (no inline
// handlers, no eval in the bundle), and the presence of the static shell
// anchors the JS and server depend on.

// parsedIndex parses the embedded, generated index.html once per test.
func parsedIndex(t *testing.T) (*html.Node, string) {
	t.Helper()
	page, err := assets.ReadFile(assetIndexHTML)
	if err != nil {
		t.Fatalf("read embedded %s: %v", assetIndexHTML, err)
	}
	doc, err := html.Parse(strings.NewReader(string(page)))
	if err != nil {
		t.Fatalf("parse %s: %v", assetIndexHTML, err)
	}
	return doc, string(page)
}

// walk visits every node in the tree.
func walk(n *html.Node, fn func(*html.Node)) {
	fn(n)
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		walk(c, fn)
	}
}

func attr(n *html.Node, key string) (string, bool) {
	for _, a := range n.Attr {
		if a.Key == key {
			return a.Val, true
		}
	}
	return "", false
}

// TestIndexServerContract pins what internal/web/server.go fills in per request:
// a single nonce'd <style> and <script>, both carrying the {{CSP_NONCE}}
// placeholder, plus the {{VERSION}} placeholder in the footer.
func TestIndexServerContract(t *testing.T) {
	doc, raw := parsedIndex(t)

	var styles, scripts []*html.Node
	walk(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		switch n.DataAtom {
		case atom.Style:
			styles = append(styles, n)
		case atom.Script:
			scripts = append(scripts, n)
		}
	})

	if len(styles) != 1 {
		t.Fatalf("want exactly 1 <style>, got %d", len(styles))
	}
	if len(scripts) != 1 {
		t.Fatalf("want exactly 1 <script>, got %d", len(scripts))
	}
	for _, n := range append(append([]*html.Node{}, styles...), scripts...) {
		nonce, ok := attr(n, "nonce")
		if !ok || nonce != templateNoncePlaceholder {
			t.Fatalf("<%s> nonce = %q, want %s", n.Data, nonce, templateNoncePlaceholder)
		}
	}

	if got := strings.Count(raw, templateNoncePlaceholder); got != 2 {
		t.Fatalf("%s count = %d, want 2", templateNoncePlaceholder, got)
	}
	if !strings.Contains(raw, templateVersionPlaceholder) {
		t.Fatalf("%s missing %s placeholder", assetIndexHTML, templateVersionPlaceholder)
	}
}

// TestIndexCSPHygiene guards the security posture the strict script-src nonce
// relies on: no inline on*= event handlers (all wiring goes through delegated
// listeners), and no eval/new Function in the bundle.
func TestIndexCSPHygiene(t *testing.T) {
	doc, _ := parsedIndex(t)

	var script string
	walk(doc, func(n *html.Node) {
		if n.Type == html.ElementNode {
			for _, a := range n.Attr {
				if strings.HasPrefix(a.Key, "on") {
					t.Errorf("inline event handler %q on <%s> breaks the CSP nonce model", a.Key, n.Data)
				}
			}
		}
		if n.Type == html.ElementNode && n.DataAtom == atom.Script && n.FirstChild != nil {
			script = n.FirstChild.Data
		}
	})

	for _, bad := range []string{"eval(", "new Function("} {
		if strings.Contains(script, bad) {
			t.Errorf("bundled script contains %q", bad)
		}
	}
}

// TestIndexShellAnchors checks the static shell still carries the element ids,
// dialogs, and table headers that the JS and server reference. These survive
// minification because they live in the src/index.html shell, not the bundle.
// What a list panel generates from its descriptor (toolbar ids, column headers)
// is pinned in the source instead.
func TestIndexShellAnchors(t *testing.T) {
	anchors := collectIndexShellAnchors(t)
	assertIndexShellIDs(t, anchors.ids)
	assertIndexShellPanels(t, anchors.panelControls, anchors.views)
	assertIndexShellTable(t, anchors.headers, anchors.dialogs)
}

type indexShellAnchors struct {
	ids     map[string]bool
	headers map[string]bool
	// panelControls is whether each data-panel shell holds the .panel-controls
	// its toolbar is rendered into; views counts the panels of each data-view.
	panelControls map[string]bool
	views         map[string]int
	dialogs       int
}

func collectIndexShellAnchors(t *testing.T) indexShellAnchors {
	t.Helper()
	doc, _ := parsedIndex(t)
	anchors := indexShellAnchors{ids: map[string]bool{}, headers: map[string]bool{}, panelControls: map[string]bool{}, views: map[string]int{}}
	walk(doc, func(node *html.Node) {
		if node.Type != html.ElementNode {
			return
		}
		if id, ok := attr(node, "id"); ok {
			anchors.ids[id] = true
		}
		if panel, ok := attr(node, "data-panel"); ok {
			anchors.panelControls[panel] = hasChildClass(node, "panel-controls")
		}
		if view, ok := attr(node, "data-view"); ok {
			anchors.views[view]++
		}
		switch node.DataAtom {
		case atom.Dialog:
			anchors.dialogs++
		case atom.Th:
			if node.FirstChild != nil && node.FirstChild.Type == html.TextNode {
				anchors.headers[strings.TrimSpace(node.FirstChild.Data)] = true
			}
		}
	})
	return anchors
}

func hasChildClass(node *html.Node, class string) bool {
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		if className, ok := attr(child, "class"); ok && strings.Contains(" "+className+" ", " "+class+" ") {
			return true
		}
	}
	return false
}

func assertIndexShellIDs(t *testing.T, ids map[string]bool) {
	t.Helper()
	for _, id := range []string{
		"topbar", "statusbar", "app-menu", "overview", "favicon", "attention", "events", "target-search", "target-search-options",
		"sessions-section", "services-section", "containers-section", "vms-section", "locks-section", "watches-section", "mounts-section",
		"apps-section", "libraries-section", "events-section", "notifiers-section", "daemon-section",
		"session-rows", "rows", "container-rows", "vm-rows", "watch-rows", "mount-rows", "app-rows", "library-rows", "locks-rows",
		"event-clear", "event-before", "event-reset-filters", "event-group", "event-more", "event-service", "event-watch", "event-kind", "event-status", "event-range",
		"state-compact-btn", "state-before",
		"action-confirm", "confirm-no-cascade", "simple-confirm", "notify-mute-dialog",
	} {
		if !ids[id] {
			t.Errorf("shell missing element id %q", id)
		}
	}
	if ids["section-nav"] {
		t.Error("shell still carries #section-nav: the overview tiles are the only way to a section")
	}
}

// assertIndexShellPanels pins the two attributes app.js reads off a panel
// shell: data-panel binds a list panel to its descriptor, whose toolbar needs
// a .panel-controls child, and data-view names the tile that leads to it.
func assertIndexShellPanels(t *testing.T, panelControls map[string]bool, views map[string]int) {
	t.Helper()
	for _, panel := range []string{"sessions", "services", "containers", "vms", "host", "mounts", "apps", "libraries"} {
		if !panelControls[panel] {
			t.Errorf("shell missing list panel %q with its .panel-controls", panel)
		}
	}
	tileViews := map[string]string{
		"services": "viewServices", "watches": "viewWatches", "mounts": "viewMounts", "sessions": "viewSessions",
		"software": "viewSoftware", "events": "viewEvents", "daemon": "viewDaemon",
	}
	for view, constant := range tileViews {
		if views[view] == 0 {
			t.Errorf("shell has no panel with data-view=%q", view)
		}
		appJSMustContain(t, "tile view", `const `+constant+` = "`+view+`";`, `view: `+constant)
	}
	for view := range views {
		if tileViews[view] == "" {
			t.Errorf("shell data-view=%q has no overview tile", view)
		}
	}
	appJSMustContain(t, "tile navigation",
		`data-open-view="${opts.view}"`,
		`["[data-open-view]", (el) => openView(el.dataset.openView || "")]`,
		`revealPanel(viewPanels(view).find(panelVisible))`,
	)
	appJSMustContain(t, "generated panel toolbar",
		`id="${p.id}-search"`, `id="${p.id}-filters"`, `id="${p.id}-count"`, `id="${p.id}-category"`,
		`data-refresh-panel="${p.refresh}"`,
	)
}

func assertIndexShellTable(t *testing.T, headers map[string]bool, dialogs int) {
	t.Helper()
	if dialogs != 5 {
		t.Errorf("want 5 <dialog> elements, got %d", dialogs)
	}
	for _, header := range []string{"CPU total", "Memory", "IO R/W", "State", "Type", "Group", "Actions"} {
		if !headers[header] {
			t.Errorf("shell missing static <th> %q", header)
		}
	}
	appJSMustContain(t, "generated column header",
		`label: "Uptime"`, `label: "FDs"`, `label: "Processes"`, `label: "Users"`,
	)
	if headers["Source"] {
		t.Errorf("shell still exposes static <th> Source")
	}
}

// TestSourceHasActiveServiceFilter pins the status chips of the three service
// panels: they are generated from one shared state list, which must keep the
// active state.
func TestSourceHasActiveServiceFilter(t *testing.T) {
	appJSMustContain(t, "service status filter",
		`data-filter="${state}"`,
		`states: serviceStatusFilterStates,`,
		`servicePanel("services", "svc",`,
		`servicePanel("containers", "container",`,
		`servicePanel("vms", "vm",`,
	)
	if states := appJSArray(t, "serviceStatusFilterStates"); !strings.Contains(states, "targetStateActive") {
		t.Errorf("serviceStatusFilterStates = %q, want it to hold targetStateActive", states)
	}
}

func TestSourceProvidesGlobalTargetSearch(t *testing.T) {
	appJSMustContain(t, "global target search",
		`function globalTargetRecords()`,
		`resetPanelFilters(p);`,
		`function openGlobalTarget(target)`,
		`function submitGlobalTargetSearch()`,
		`history.replaceState(null, "", "#" + target.kind.prefix + target.name)`,
		`record.value.toLowerCase().includes(query)`,
		`e.key.toLowerCase() === "k"`,
		"`mount-row-${detailDomKey(m.name || m.path || \"mount\")}`",
	)
}

func TestEventFiltersUseGuidedSelects(t *testing.T) {
	doc, _ := parsedIndex(t)
	for _, id := range []string{"event-service", "event-watch", "event-kind", "event-status", "event-range"} {
		node := nodeByID(doc, id)
		if node == nil || node.DataAtom != atom.Select {
			t.Errorf("event filter %q is not a select", id)
		}
	}
	// The everyday row is the window and the error toggle. Service, watch,
	// kind and status stay one click away with the exact dates and the clear.
	more := nodeByID(doc, "event-more-controls")
	if more == nil {
		t.Fatal("shell missing #event-more-controls")
	}
	for _, id := range []string{"event-service", "event-watch", "event-kind", "event-status", "event-from", "event-to", "event-clear"} {
		node := nodeByID(doc, id)
		if node == nil || !hasAncestorID(node, "event-more-controls") {
			t.Errorf("event control %q is not inside #event-more-controls", id)
		}
	}
	for _, id := range []string{"event-range", "event-errors", "event-group", "event-reset-filters"} {
		node := nodeByID(doc, id)
		if node == nil {
			t.Errorf("shell missing event control %q", id)
			continue
		}
		if hasAncestorID(node, "event-more-controls") {
			t.Errorf("everyday event control %q is inside #event-more-controls", id)
		}
	}
	appJSMustContain(t, "saved rare event filter stays disclosed",
		`ef.from || ef.to || ef.service || ef.watch || ef.kind || ef.status`,
	)
}

func hasAncestorID(n *html.Node, id string) bool {
	for p := n; p != nil; p = p.Parent {
		if v, ok := attr(p, "id"); ok && v == id {
			return true
		}
	}
	return false
}

func TestSourceUsesStableEventCursorPagination(t *testing.T) {
	apiText := srcFile(t, "api.js")
	for _, marker := range []string{
		`const apiQueryBeforeID = "before_id"`,
	} {
		if !strings.Contains(apiText, marker) {
			t.Errorf("API module missing event pagination marker %q", marker)
		}
	}
	text := srcFile(t, "app.js")
	for _, marker := range []string{
		`params.set(apiQueryBeforeID, String(eventNextBeforeID))`,
		`function loadOlderEvents()`,
		`return e.id ?`,
	} {
		if !strings.Contains(text, marker) {
			t.Errorf("source missing event pagination marker %q", marker)
		}
	}
}

// TestSourceAPIUsesSharedContractValues keeps the browser client aligned with
// the Go API contract that sermoctl imports. The browser uses paths without a
// leading slash so it can work below a reverse-proxy path prefix.
func TestSourceAPIUsesSharedContractValues(t *testing.T) {
	text := srcFile(t, "api.js")
	for _, marker := range []string{
		`const csrfHeader = "` + HeaderCSRF + `";`,
		`const csrfHeaderValue = "` + CSRFHeaderValue + `";`,
		`export const apiHeaderGeneration = "` + HeaderGeneration + `";`,
		`export const apiHeaderConfirm = "` + HeaderConfirm + `";`,
		`export const apiApplicationsPath = "` + strings.TrimPrefix(APIPathApplications, "/") + `";`,
		`const apiEventsPath = "` + strings.TrimPrefix(APIPathEvents, "/") + `";`,
		`const apiEventsClearPath = "` + strings.TrimPrefix(APIPathEventsClear, "/") + `";`,
		`export const apiServicesPath = "` + strings.TrimPrefix(APIPathServices, "/") + `";`,
		`export const apiWatchesPath = "` + strings.TrimPrefix(APIPathWatches, "/") + `";`,
		`export const apiQueryBefore = "` + APIQueryBefore + `";`,
		`export const apiQueryLimit = "` + APIQueryLimit + `";`,
		`export const apiQueryStartTicks = "` + APIQueryStartTicks + `";`,
		`const apiQueryEscalate = "` + APIQueryEscalate + `";`,
		`export const apiQueryBy = "` + APIQueryBy + `";`,
		`const apiSuffixDBQueries = "/` + APISegmentDBQueries + `";`,
		`const apiSuffixProcesses = "/` + APISegmentProcesses + `";`,
		`const apiActionKill = "` + APIActionKill + `";`,
	} {
		if !strings.Contains(text, marker) {
			t.Errorf("API module missing shared contract value %q", marker)
		}
	}
}

func TestSourceSeparatesAPIAndFormattingModules(t *testing.T) {
	app := srcFile(t, "app.js")
	api := srcFile(t, "api.js")
	format := srcFile(t, "format.js")
	for _, marker := range []string{`from "./api.js"`, `from "./format.js"`} {
		if !strings.Contains(app, marker) {
			t.Errorf("app source missing module import %q", marker)
		}
	}
	for name, source := range map[string]string{"api": api, "format": format} {
		if !strings.Contains(source, "export function") {
			t.Errorf("%s module exports no functions", name)
		}
	}
	for _, retired := range []string{"function csrfPostOptions()", "function fmtNum("} {
		if strings.Contains(app, retired) {
			t.Errorf("app source still owns extracted helper %q", retired)
		}
	}
}

func TestSourceSharesWatchPanelDescriptorsWithBuilder(t *testing.T) {
	app := srcFile(t, "app.js")
	descriptors := srcFile(t, "watch-panels.json")
	if !strings.Contains(app, `import watchPanelDescriptors from "./watch-panels.json"`) {
		t.Fatal("app does not import shared watch panel descriptors")
	}
	for _, key := range []string{`"host"`} {
		if !strings.Contains(descriptors, `"key": `+key) {
			t.Errorf("watch panel descriptors missing key %s", key)
		}
	}
}

func nodeByID(doc *html.Node, id string) *html.Node {
	var found *html.Node
	walk(doc, func(n *html.Node) {
		if found != nil || n.Type != html.ElementNode {
			return
		}
		if v, ok := attr(n, "id"); ok && v == id {
			found = n
		}
	})
	return found
}

// assertAttrEquals asserts #id exists in the shell and its attribute name
// equals want.
func assertAttrEquals(t *testing.T, doc *html.Node, id, name, want string) {
	t.Helper()
	el := nodeByID(doc, id)
	if el == nil {
		t.Errorf("shell missing #%s", id)
		return
	}
	if got, ok := attr(el, name); !ok || got != want {
		t.Errorf("#%s %s = %q, want %q", id, name, got, want)
	}
}

// assertAttrContains asserts #id exists in the shell and its attribute name
// contains want.
func assertAttrContains(t *testing.T, doc *html.Node, id, name, want string) {
	t.Helper()
	el := nodeByID(doc, id)
	if el == nil {
		t.Errorf("shell missing #%s", id)
		return
	}
	if got, ok := attr(el, name); !ok || !strings.Contains(got, want) {
		t.Errorf("#%s %s = %q, want it to contain %q", id, name, got, want)
	}
}

// nodeText returns the trimmed text content of a node.
func nodeText(node *html.Node) string {
	var text strings.Builder
	walk(node, func(child *html.Node) {
		if child.Type == html.TextNode {
			text.WriteString(child.Data)
		}
	})
	return strings.TrimSpace(text.String())
}

// bundledNode returns the text of the last matching inline element (script or
// style) in the built index document, failing when none is present.
func bundledNode(t *testing.T, a atom.Atom, what string) string {
	t.Helper()
	doc, _ := parsedIndex(t)
	var text string
	walk(doc, func(n *html.Node) {
		if n.Type == html.ElementNode && n.DataAtom == a && n.FirstChild != nil {
			text = n.FirstChild.Data
		}
	})
	if text == "" {
		t.Fatalf("bundled %s missing", what)
	}
	return text
}

func bundledScript(t *testing.T) string {
	t.Helper()
	return bundledNode(t, atom.Script, "script")
}

func bundledCSS(t *testing.T) string {
	t.Helper()
	return bundledNode(t, atom.Style, "style")
}

// srcFile returns one authored dashboard source file, as the tests that pin
// markers esbuild would mangle read it.
func srcFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("src/" + name)
	if err != nil {
		t.Fatalf("read src/%s: %v", name, err)
	}
	return string(data)
}

// appJSArray returns the body of a `const name = [ … ];` literal in src/app.js.
func appJSArray(t *testing.T, name string) string {
	t.Helper()
	src := srcFile(t, "app.js")
	_, rest, found := strings.Cut(src, "const "+name+" = [")
	body, _, closed := strings.Cut(rest, "];")
	if !found || !closed {
		t.Fatalf("src/app.js has no array literal %s", name)
	}
	return body
}

// appJSMustContain reads src/app.js once and asserts every marker is present,
// labelling failures with what.
func appJSMustContain(t *testing.T, what string, markers ...string) {
	t.Helper()
	text := srcFile(t, "app.js")
	for _, marker := range markers {
		if !strings.Contains(text, marker) {
			t.Errorf("source missing %s marker %q", what, marker)
		}
	}
}

// cssBundleMustContain asserts every needle appears in the space-stripped CSS
// bundle, labelling failures with what.
func cssBundleMustContain(t *testing.T, what string, needles ...string) {
	t.Helper()
	css := strings.ReplaceAll(bundledCSS(t), " ", "")
	for _, needle := range needles {
		if !strings.Contains(css, needle) {
			t.Errorf("bundled CSS missing %s marker %q", what, needle)
		}
	}
}

func TestSourceLoadDefersWatchesWithoutStaleFastPathReference(t *testing.T) {
	text := srcFile(t, "app.js")
	watchesFetch := strings.Index(text, `getJSONResult(apiWatchesPath, null, generation)`)
	primaryRender := strings.Index(text, `renderStatus({`)
	if watchesFetch < 0 || watchesFetch < primaryRender {
		t.Fatalf("load() no longer defers api/watches")
	}
	if strings.Contains(text, "if (watches) renderWatches(watches);") {
		t.Fatalf("load() references stale watches binding before deferred fetch")
	}
}

func TestSourceLoadReportsPartialRefreshBeforeAdvancingFreshness(t *testing.T) {
	text := srcFile(t, "app.js")
	for _, needle := range []string{
		`getJSONResult(apiServicesPath, null)`,
		`getJSONResult(apiSessionsPath, null)`,
		`snapshotResult(snapshot, "sessions", null)`,
		`["watches", watchesResult]`,
		`["applications", appsResult]`,
		`["libraries", librariesResult]`,
		`["events", eventsResult]`,
		`showPartialRefresh(failures)`,
		`fully updated ${fmtSince`,
	} {
		if !strings.Contains(text, needle) {
			t.Errorf("source missing partial-refresh marker %q", needle)
		}
	}
	failureCheck := strings.Index(text, "if (failures.length)")
	freshnessAdvance := strings.LastIndex(text, "lastRefresh = Date.now()")
	if failureCheck < 0 || freshnessAdvance < failureCheck {
		t.Fatalf("full-refresh timestamp advances before partial failures are handled")
	}
}

// TestSourceDrawsEveryAvailabilityPanelThroughOneRenderer pins the reuse the
// dashboard depends on: a service detail, a host watch and an application all
// draw availability with the same panel, the same 1h..1y selector and the same
// loader. A second renderer is precisely what once let an application present
// the same figure as a selector-less band that read nothing like the service's.
func TestSourceDrawsEveryAvailabilityPanelThroughOneRenderer(t *testing.T) {
	appJSMustContain(t, "shared availability panel",
		"${slaChartPanel(d.name)}",
		"${w.keeps_sla ? renderSLASection(watchSLAKey(w.name)) : nothing}",
		"${a.keeps_sla ? renderSLASection(appSLAKey(a.name)) : nothing}",
		`winButtons(metricWins, win, "setSLAWin", "Availability time window", key)`,
	)
	src := srcFile(t, "app.js")
	// A state band draws through the same owner: its panels render only via
	// slaChartPanel and load only via loadSLAPanel, with a warning-severity band
	// capping its failing colour at amber inside slaStrip itself.
	appJSMustContain(t, "state band through the one renderer",
		"slaChartPanel(watchBandKey(w.name, metric.name)",
		"slaChartPanel(svcBandKey(d.name, metric.check, metric.name)",
		"const band = opts.warn && cell.down > 0 ? \"sla-down-low\" : slaDownBand(cell.down);",
	)
	// Its definition plus loadSLAPanel's single call. A third occurrence means a
	// surface started drawing its own availability chart again — the band panels
	// included, which reach it only through loadSLAPanel.
	if n := strings.Count(src, "drawSLAChart("); n != 2 {
		t.Errorf("drawSLAChart appears %d times, want 2 (defined once, called once from loadSLAPanel)", n)
	}
}

func TestSourceFullyRefreshesExpandedServicesEveryDashboardPoll(t *testing.T) {
	text := srcFile(t, "app.js")
	start := strings.Index(text, "function refreshExpandedServices(opts = {})")
	if start < 0 {
		t.Fatal("refreshExpandedServices source block not found")
	}
	end := strings.Index(text[start:], "async function refreshExpandedWatches(generation")
	if end < 0 {
		t.Fatal("refreshExpandedServices source block end not found")
	}
	body := text[start : start+end]
	if !strings.Contains(body, "Promise.all(keys.map((key) => loadExpansionFor(key, generation)))") {
		t.Fatal("expanded services are not fully loaded on each dashboard refresh")
	}
	for _, marker := range []string{
		"expandedServicesPromise = refreshExpandedServices({ generation })",
		`["service details", { ok: expandedServicesOK }]`,
		`["watch details", { ok: expandedWatchesOK }]`,
		`["application details", { ok: expandedApplicationsOK }]`,
		"const results = await Promise.all(pending)",
		"return hydrateServiceDetail(detailData, generation)",
		"const expLoading = new Map()",
	} {
		if !strings.Contains(text, marker) {
			t.Errorf("source missing coordinated detail-refresh marker %q", marker)
		}
	}
	for _, retired := range []string{"SVC_EXPAND_FULL_EVERY", "svcExpandRefreshTick", "refreshServiceExpansionLight", "periodicFull"} {
		if strings.Contains(text, retired) {
			t.Errorf("source still contains partial expansion refresh path %q", retired)
		}
	}
}

func TestSourceSerializesDashboardRefreshes(t *testing.T) {
	text := srcFile(t, "app.js")
	for _, marker := range []string{
		"function load()",
		"async function runLoadQueue()",
		"await performLoad()",
		"async function performLoad()",
		"await load();\n    scheduleRefresh();",
	} {
		if !strings.Contains(text, marker) {
			t.Errorf("source missing serialized-refresh marker %q", marker)
		}
	}
	if strings.Contains(text, "setInterval(() => { if (document.hidden) return; load(); }") {
		t.Fatal("dashboard polling can still overlap through setInterval")
	}
}

func TestSourceUsesDashboardSnapshotWithGranularFallback(t *testing.T) {
	appJSMustContain(t, "aggregate-dashboard",
		"getJSONResult(dashboardAPI(daemonMetricWindow), null)",
		"if (aggregate.ok)",
		`getJSONResult(apiServicesPath, null)`,
		`snapshotResult(snapshot, "host_metrics", [])`,
		"const generation = Number(snapshot.generation) || aggregate.generation",
		"function generationMismatch(res, expectedGeneration)",
		"getJSONResult(apiWatchesPath, null, generation)")
}

func TestSourceStartsReadOnlyUntilWhoamiSucceeds(t *testing.T) {
	appJSMustContain(t, "whoami fail-closed", `let me = { can_act: false, role: "", auth: true };`)
}

func TestSourceMetricChartRendersZeroValuedSeries(t *testing.T) {
	text := srcFile(t, "app.js")
	if strings.Contains(text, "if (maxV <= 0) return") {
		t.Fatalf("metric chart still treats all-zero samples as no data")
	}
	for _, needle := range []string{
		"if (!pts.length) return '<span class=\"muted\">No data yet for this window.</span>';",
		"const scaleMax = maxV > 0 ? maxV : 1;",
		"Service latency chart (",
		"${label} runtime metric chart",
		"Daemon IO metric chart",
	} {
		if !strings.Contains(text, needle) {
			t.Fatalf("metric chart missing zero-valued-series marker %q", needle)
		}
	}
}

// TestSourceFormatsEveryMetricSummaryThroughOneHelper pins "one type, one
// formatter" for a measured series: latency, named check metrics and service
// runtime metrics all render avg/min/max through metricSeriesSummary, which
// formats through fmtMetricValue. The latency panel used to hand-format with
// fmtNum and a literal unit, so the same number read "12.34 ms" in the summary
// line and "12.34ms" in that same panel's chart axis and tooltips.
func TestSourceFormatsEveryMetricSummaryThroughOneHelper(t *testing.T) {
	text := srcFile(t, "app.js")
	if strings.Contains(text, "fmtNum(s.avg, 2)") {
		t.Error("a metric summary hand-formats its average again instead of using fmtMetricValue")
	}
	if !strings.Contains(text, "function metricPanelContent(series, fallbackUnit, win, chartLabel) {") {
		t.Error("source missing metricPanelContent, the one place a series becomes a summary and a chart")
	}
	// Definition plus the single call inside metricPanelContent. Every panel — a
	// latency check, a named check metric, service and daemon runtime, a watch
	// metric — reaches both through it, so a series cannot be summarised in one
	// unit and plotted in another.
	for _, fn := range []string{"metricSeriesSummary(", "drawMetricChart("} {
		if n := strings.Count(text, fn); n != 2 {
			t.Errorf("%s appears %d times, want 2 (defined once, called once from metricPanelContent)", fn, n)
		}
	}
}

// TestSourceBuildsRuntimeMetricPanelsFromOneList pins that the CPU/memory/IO trio
// is written once. The service detail and the daemon panel both render
// runtimeMetricPanels over runtimeMetricDefs, instead of three hand-written copies
// each — the daemon's in a dialect of its own, with no titles and no per-chart
// summary. The hand-written copies had already drifted: a panel titled "Memory"
// carried a summary line that said "memory".
func TestSourceBuildsRuntimeMetricPanelsFromOneList(t *testing.T) {
	appJSMustContain(t, "shared runtime metric panels",
		"function runtimeMetricPanels(idFor) {",
		"runtimeMetricPanels((key, suffix) => serviceRuntimeMetricDomID(d.name, key, suffix))",
		"litRender(runtimeMetricPanels(daemonMetricDomID), grid)",
	)
	src := srcFile(t, "app.js")
	// metricPanelBody, the SLA panel's own heading and the "no latency checks"
	// placeholder. A fourth means a panel was hand-written again.
	if n := strings.Count(src, `class="metric-title"`); n != 3 {
		t.Errorf("metric-title is emitted from %d places, want 3", n)
	}
	// metricSeriesSummary is the only producer of a metric average.
	if n := strings.Count(src, "avg <b>"); n != 1 {
		t.Errorf("a metric average is formatted in %d places, want 1", n)
	}
}

// TestSourceLoadsEveryGraphPanelThroughOneProtocol pins that a summary-plus-chart
// panel is filled by loadMetricPanel and not by its own copy of the fetch
// protocol. Four loaders each carried that copy — find the pair of elements, bail
// if either is missing, run the window protocol, paint, and on failure write a
// message of its own wording and severity into the summary. The protocol is where
// the staleness rules live, so a copy is a place they can be got wrong.
func TestSourceLoadsEveryGraphPanelThroughOneProtocol(t *testing.T) {
	appJSMustContain(t, "shared panel loader",
		"function loadMetricPanel(windowKey, summaryID, chartID, generation, url, content, what) {",
		"function paintMetricPanel(summaryID, chartID, painted) {",
		"function metricPanelContent(series, fallbackUnit, win, chartLabel) {",
		"function failMetricPanel(summaryID, chartID, what, err) {",
	)
	src := srcFile(t, "app.js")
	// Its definition, loadMetricPanel, the runtime loader that fills three panels
	// from one request, and the per-check SLA cell, which has no summary line.
	if n := strings.Count(src, "loadServiceWindowGraph("); n != 4 {
		t.Errorf("loadServiceWindowGraph has %d mentions, want its definition plus three callers", n)
	}
}

func TestSourceComposesServiceScopedWatchMetricsIntoServiceDetail(t *testing.T) {
	appJSMustContain(t, "service-scoped watch metrics in service detail",
		"function serviceScopedWatchMetricEntries(service) {",
		"w.scope === watchScopeService && w.name.startsWith(prefix)",
		"function serviceCurrentMetricCells(d) {",
		"${serviceCurrentMetricCells(d)}",
		"serviceScopedWatchMetricEntries(d.name)",
		"(win) => watchMetricsAPI(entry.watch.name, entry.metric.name, win)",
	)
}

func TestSourceKeepsMetricSelectionPerService(t *testing.T) {
	text := srcFile(t, "app.js")
	for _, marker := range []string{
		`const serviceMetricStates = new Map()`,
		`function serviceMetricState(name)`,
		`serviceMetricStates: Object.fromEntries(serviceMetricStates)`,
		`data-window-service="${service || nothing}"`,
		`const windowSetters = { setMetricWin,`,
		`setWindow(el.dataset.windowValue || "", el.dataset.windowService || "")`,
		`serviceMetricState(name).window !== win`,
	} {
		if !strings.Contains(text, marker) {
			t.Errorf("source missing per-service metric state marker %q", marker)
		}
	}
	for _, retired := range []string{`let metricCheck = ""`, `let metricWindow = "24h"`} {
		if strings.Contains(text, retired) {
			t.Errorf("source still contains global metric state %q", retired)
		}
	}
}

// TestIndexAccessibilityTargetSize pins WCAG 2.5.8 minimum hit targets in the
// committed CSS bundle (row toggles, table action buttons, event more/less).
func TestIndexAccessibilityTargetSize(t *testing.T) {
	cssBundleMustContain(t, "target-size",
		".row-toggle{",
		"min-height:24px",
		"min-width:24px",
		".event-msgbutton{",
		".actionsbutton{",
	)
}

// TestIndexAccessibilityForcedColors pins the Windows High Contrast Mode
// handling: the graphical meters whose value is carried only by colored
// width/segments must opt out of color flattening and keep a visible track
// border so they stay perceivable when author backgrounds collapse.
func TestIndexAccessibilityForcedColors(t *testing.T) {
	cssBundleMustContain(t, "forced-colors",
		"@media(forced-colors:active)",
		"forced-color-adjust:none",
		"1pxsolidCanvasText",
	)
}

// TestIndexOperationOutcomeMarks pins the service button forecast marks: amber
// for an operation that would be blocked, red (--crit, not --critical) for one
// that would fail, and a pulse bounded to three .8s iterations, under the 5s
// WCAG 2.2.2 limit for motion nobody asked for.
func TestIndexOperationOutcomeMarks(t *testing.T) {
	cssBundleMustContain(t, "operation outcome marks",
		".outcome-blocked{--outcome:var(--warn)}",
		".outcome-failed{--outcome:var(--crit)}",
		".outcome-pulse{animation:outcome-pulse.8sease-in-out3}",
		"@keyframesoutcome-pulse{",
		".outcome-badge{",
		".op-dot.blocked{animation:none}",
		// The pressed suspend toggle shows the outcome border, not its paused one.
		".paneltbody.icon-btn:is(.outcome-blocked,.outcome-failed):is(:hover,:focus-visible,[aria-pressed=true]){border-color:var(--outcome)}",
		".sla-bar-seg,.outcome-badge{border:1pxsolidCanvasText}}",
	)
	appJSMustContain(t, "operation outcome marks",
		`const outcomePulseClass = "outcome-pulse";`,
		"const outcomePulseMs = 2400;",
		"outcome-${mark.outcome}",
		`<span class="outcome-badge" aria-hidden="true">`,
		`actionHintID("svc", s.name, action, "outcome")`,
		"noteOperationForecasts(services);",
		"document.addEventListener(domEventAnimationEnd,",
	)
}

func TestIndexWatchReadingLongValuesWrap(t *testing.T) {
	css := strings.ReplaceAll(bundledCSS(t), " ", "")
	for _, needle := range []string{
		".watch-reading-long{grid-column:1/-1}",
		".watch-reading-value{overflow-wrap:anywhere;word-break:break-word;white-space:normal}",
	} {
		if !strings.Contains(css, needle) {
			t.Errorf("bundled CSS missing long-reading wrap marker %q", needle)
		}
	}
	script := bundledScript(t)
	for _, needle := range []string{
		"issuer",
		"watch-reading-long",
		"watch-reading-value",
	} {
		if !strings.Contains(script, needle) {
			t.Errorf("bundled script missing long-reading marker %q", needle)
		}
	}
}

func TestIndexResponsiveTablesDoNotKeepDesktopMinWidth(t *testing.T) {
	css := strings.ReplaceAll(bundledCSS(t), " ", "")
	// No list table carries a width floor of its own, so there is none for a
	// narrow viewport to undo: a floor would bring back the page-wide scroll.
	for _, table := range []string{"services-table", "watch-table", "apps-table", "mount-table", "sessions-table"} {
		rule := "." + table + "{"
		for rest := css; ; {
			at := strings.Index(rest, rule)
			if at < 0 {
				break
			}
			rest = rest[at+len(rule):]
			body, _, _ := strings.Cut(rest, "}")
			if strings.Contains(";"+body, ";min-width:") {
				t.Errorf("bundled CSS gives .%s a min-width (%s)", table, body)
			}
		}
	}
	for _, needle := range []string{
		"--topbar-h:0px",
		"top:var(--topbar-h)",
		".services-table.actions{min-width:7.5rem;max-width:12rem;white-space:normal}",
		".actionsbutton{margin:0.1rem.1rem0}",
		"#notifiers-sectionth:nth-child(3)",
		".footer-version{font-size:.76rem;overflow-wrap:anywhere}",
	} {
		if !strings.Contains(css, needle) {
			t.Errorf("bundled CSS missing responsive action marker %q", needle)
		}
	}
}

// TestIndexDetailDedupesVisibleColumns pins the two halves of the expansion's
// deduplication: the CSS that hides a General data field while its table column is
// on screen, and the per-field classes that say which breakpoint drops that column.
// They live in different files and would otherwise drift silently — a field left
// unclassed is shown twice, a field classed for the wrong breakpoint disappears at a
// width where its column is already gone.
func TestIndexDetailDedupesVisibleColumns(t *testing.T) {
	cssBundleMustContain(t, "detail dedup",
		".runtime-grid>.col-dup{display:none}",
		"@media(max-width:1420px){.runtime-grid>.col-dup-1420{display:block}}",
		"@media(max-width:640px){.runtime-grid>.col-dup-640{display:block}}",
	)
	// All three selectors have equal specificity, so the media queries only override
	// the base hide rule by coming after it.
	css := strings.ReplaceAll(bundledCSS(t), " ", "")
	base := strings.Index(css, ".runtime-grid>.col-dup{display:none}")
	for _, reveal := range []string{
		".runtime-grid>.col-dup-1420{display:block}",
		".runtime-grid>.col-dup-640{display:block}",
	} {
		if at := strings.Index(css, reveal); at >= 0 && at < base {
			t.Errorf("detail reveal rule %q precedes the base hide rule and cannot override it", reveal)
		}
	}

	// Each field whose column the responsive rules retire, paired with the constant
	// naming that breakpoint. Asserted against the source because the constants are
	// what carry the mapping — the bundle only holds their minified names.
	for _, field := range []struct{ label, cls string }{
		{"Uptime", "colDupWide"},
		{"CPU total", "colDupWide"},
		{"Memory", "colDupWide"},
		{"IO R/W", "colDupWide"},
		{"Last event", "colDupPhone"},
		{"Strays", "colDupPhone"},
	} {
		appJSMustContain(t, "deduplicated detail field",
			`<div class="${`+field.cls+`}"><span class="muted">`+field.label+`</span>`)
	}
	appJSMustContain(t, "detail dedup class",
		`const colDupWide = "col-dup col-dup-1420";`,
		`const colDupPhone = "col-dup col-dup-640";`,
	)

	// Name and State anchor the expansion at every width; Category and the thread
	// count have no columns, so none of these fields may be deduplicated: each
	// must sit in a bare <div>. Asserted positively, because "does not contain
	// col-dup" would silently pass on any change to how the class is spelled.
	for _, label := range []string{"Name", "State", "Category", "FDs / Threads"} {
		appJSMustContain(t, "always-visible detail field",
			`<div><span class="muted">`+label+`</span>`)
	}

	script := bundledScript(t)
	// The expansion no longer repeats the row: no name heading, no "General data"
	// heading, and no process summary or totals line restating the grid.
	// "core peak" belongs with them: the busiest-thread figure moved into the process
	// table, where it names the process it belongs to instead of floating as a total.
	for _, bad := range []string{"detail-totals", "detail-summary", "General data", "Service totals", "core peak"} {
		if strings.Contains(script, bad) {
			t.Errorf("bundled script still contains removed expansion marker %q", bad)
		}
	}
}

func TestIndexServiceActionsUseSinglePowerButton(t *testing.T) {
	script := bundledScript(t)
	for _, bad := range []string{"start-only", "start only", "data-no-cascade"} {
		if strings.Contains(script, bad) {
			t.Errorf("bundled script still contains removed service action marker %q", bad)
		}
	}
	for _, needle := range []string{
		"also applies to:",
		"can_reload",
		"service does not support reload",
		"service is already running",
		"service is already stopped",
		"Start service ",
		"Stop service ",
		"Reload service ",
	} {
		if !strings.Contains(script, needle) {
			t.Errorf("bundled script missing service action marker %q", needle)
		}
	}
}

func TestSourceCompactsRowActionsWithoutChangingDispatch(t *testing.T) {
	appJSMustContain(t, "compact action",
		`data-service-action="${action}"`,
		`data-watch-action="${action}"`,
		`data-mount-action="${action}"`,
		`mountActionButton(m, actionUmount,`,
		`act(el.dataset.service || "", el.dataset.serviceAction || "")`)
}

func TestSourceStopConfirmsWithoutEnginePreflight(t *testing.T) {
	appJSMustContain(t, "stop confirm without engine preflight",
		`const serviceConfirmActions = [actionStart, actionStop, actionRestart, actionRepair, actionPause];`,
		`const servicePreflightActions = [actionStart, actionRestart, actionRepair];`,
		`if (isServiceConfirmAction(action) && !(await confirmAction(name, action))) return;`,
	)
}

func TestSourceFailedWatchFilterIncludesMissing(t *testing.T) {
	appJSMustContain(t, "failed watch filter includes missing",
		`if (status === targetStateFailed) return isWatchAttention(w);`,
		`counts[targetStateFailed] = (watches || []).filter(isWatchAttention).length;`,
		`const failedWatches = watches.filter(isWatchAttention);`,
	)
}

func TestSourceNetworkWatchTypesUseCanonicalCheckNames(t *testing.T) {
	appJSMustContain(t, "canonical network watch types",
		`const networkWatchTypes = new Set(["conntrack", "firewall_rules", "icmp", "net", "route", "tcp_connections"]);`,
	)
}

// TestIndexAccessibilitySectionHeadings pins the per-section <h2> headings that
// let screen-reader users navigate the dashboard by heading: every panel
// carries one in its summary.
func TestIndexAccessibilitySectionHeadings(t *testing.T) {
	doc, _ := parsedIndex(t)
	headings := map[string]bool{}
	walk(doc, func(n *html.Node) {
		if n.Type != html.ElementNode || n.DataAtom != atom.H2 {
			return
		}
		headings[nodeText(n)] = true
	})
	for _, want := range []string{
		"Services", "Containers", "Virtual machines", "Installed applications", "Installed libraries",
		"Sessions", "Runtime locks", "Watches", "Events", "Mount units", "Notifiers",
		"Daemon",
	} {
		if !headings[want] {
			t.Errorf("missing section heading <h2> %q", want)
		}
	}
}

// TestIndexAccessibilityBundle pins a11y string markers that survive esbuild
// minification in the committed dashboard bundle (attribute names, SR hints,
// disclosure wiring). It does not execute JS or assert on mangled identifiers.
func TestIndexAccessibilityBundle(t *testing.T) {
	script := bundledScript(t)
	for _, needle := range []string{
		"aria-controls",
		"aria-describedby",
		"aria-expanded",
		"data-event-toggle",
		"operation in progress",
		"Disconnected — retrying",
		`"services"} panel`,
		"-msg",
		"-panel",
		"visually-hidden",
		"watch is starting",
		"event-grp-panel",
		"Graph time window",
		"chart-data",
		"Chart data",
		"lock is still active",
		"SLA chart data",
		"preflight not available for this action",
		"service is disabled in configuration",
		"Confirm:",
		"Start service ",
		"Monitor watch ",
		"}-gauge",
		"service details",
		"Run preflight checks for ",
		"Show full event message",
		"Open service ",
		"group (",
	} {
		if !strings.Contains(script, needle) {
			t.Errorf("bundled script missing a11y marker %q", needle)
		}
	}
}

// TestIndexAccessibilityShell pins structural WCAG helpers in the static HTML
// shell: page language, skip link, live regions, labelled filter groups, and
// table captions with column scope.
func TestIndexAccessibilityShell(t *testing.T) {
	doc, _ := parsedIndex(t)

	var htmlLang string
	var skipHref string
	var mainTab string
	walk(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		switch n.DataAtom {
		case atom.Html:
			if lang, ok := attr(n, "lang"); ok {
				htmlLang = lang
			}
		case atom.A:
			if cls, ok := attr(n, "class"); ok && strings.Contains(cls, "skip-link") {
				skipHref, _ = attr(n, "href")
			}
		case atom.Main:
			if id, ok := attr(n, "id"); ok && id == "main-content" {
				mainTab, _ = attr(n, "tabindex")
			}
		}
	})
	if htmlLang != "en" {
		t.Errorf(`<html lang> = %q, want "en"`, htmlLang)
	}
	if skipHref != "#main-content" {
		t.Errorf("skip link href = %q, want #main-content", skipHref)
	}
	if mainTab != "-1" {
		t.Errorf(`<main id="main-content"> tabindex = %q, want "-1"`, mainTab)
	}

	attention := nodeByID(doc, "attention")
	if attention == nil {
		t.Fatal(`shell missing #attention`)
	}
	for _, pair := range [][2]string{{"role", "alert"}, {"aria-live", "assertive"}, {"aria-atomic", "true"}} {
		if got, ok := attr(attention, pair[0]); !ok || got != pair[1] {
			t.Errorf(`#attention %s = %q, want %q`, pair[0], got, pair[1])
		}
	}

	eventControls := nodeByID(doc, "event-controls")
	if eventControls == nil {
		t.Fatal(`shell missing #event-controls`)
	}
	if role, ok := attr(eventControls, "role"); !ok || role != "group" {
		t.Errorf(`#event-controls role = %q, want "group"`, role)
	}
	if label, ok := attr(eventControls, "aria-label"); !ok || label != "Filter events" {
		t.Errorf(`#event-controls aria-label = %q, want "Filter events"`, label)
	}
	if nodeByID(doc, "search-shortcut-hint") == nil {
		t.Fatal(`shell missing #search-shortcut-hint`)
	}
	for _, id := range []string{"event-before-hint", "state-before-hint"} {
		if nodeByID(doc, id) == nil {
			t.Errorf("shell missing %q", id)
		}
	}

	// The status chips of a list panel are generated: one labelled group per
	// panel, and the service panels keep their monitored chip.
	appJSMustContain(t, "labelled filter group",
		`id="${p.id}-filters" class="filters" role="group" aria-label="Filter ${p.label} by ${p.statusLabel || "state"}"`,
		`aria-pressed="${pressed ? domBoolTrue : domBoolFalse}"`,
	)
	if states := appJSArray(t, "serviceStatusFilterStates"); !strings.Contains(states, "targetStateMonitored") {
		t.Errorf("serviceStatusFilterStates = %q, want it to hold targetStateMonitored", states)
	}

	captions := 0
	thMissingScope := 0
	walk(doc, func(n *html.Node) {
		if n.Type != html.ElementNode {
			return
		}
		switch n.DataAtom {
		case atom.Caption:
			captions++
		case atom.Th:
			if scope, ok := attr(n, "scope"); !ok || scope != "col" {
				thMissingScope++
			}
		}
	})
	if captions < 11 {
		t.Errorf("want at least 11 <caption> elements, got %d", captions)
	}
	if thMissingScope > 0 {
		t.Errorf("want scope=col on every shell <th>, %d missing", thMissingScope)
	}

	for _, spec := range []struct {
		id     string
		live   string
		atomic string
	}{
		{"host-status", "off", ""},
		{"statusbar", "off", ""},
		{"err", "polite", ""},
		{"op-live", "polite", ""},
	} {
		el := nodeByID(doc, spec.id)
		if el == nil {
			t.Errorf("shell missing live region id %q", spec.id)
			continue
		}
		if live, ok := attr(el, "aria-live"); !ok || live != spec.live {
			t.Errorf("#%s aria-live = %q, want %q", spec.id, live, spec.live)
		}
		if spec.live == "off" {
			if role, ok := attr(el, "role"); ok {
				t.Errorf("#%s role = %q, want no implicit live-region role", spec.id, role)
			}
		}
		if spec.atomic != "" {
			if atomic, ok := attr(el, "aria-atomic"); !ok || atomic != spec.atomic {
				t.Errorf("#%s aria-atomic = %q, want %q", spec.id, atomic, spec.atomic)
			}
		}
	}

	assertAttrEquals(t, doc, "overview", "role", "region")
	assertAttrEquals(t, doc, "overview", "aria-label", "Overview")
	assertAttrEquals(t, doc, "app-footer", "role", "contentinfo")
	assertAttrEquals(t, doc, "panic-banner", "aria-live", "assertive")
	assertAttrEquals(t, doc, "brand-dot", "aria-hidden", "true")

	if nodeByID(doc, "simple-confirm") == nil {
		t.Error(`shell missing #simple-confirm dialog`)
	}
	if nodeByID(doc, "confirm-preflight-hint") == nil {
		t.Error(`shell missing #confirm-preflight-hint`)
	}

	assertAttrContains(t, doc, "panic-btn", "aria-label", "panic mode")
	assertAttrEquals(t, doc, "confirm-preflight-btn", "aria-label", "Run preflight checks")
	assertAttrEquals(t, doc, "panic-cancel-btn", "aria-label", "Cancel panic mode change")
	assertAttrEquals(t, doc, "confirm-cancel-btn", "aria-label", "Cancel service operation")
	assertAttrEquals(t, doc, "confirm-action-btn", "aria-label", "Confirm service operation")
	assertAttrEquals(t, doc, "refresh-select", "aria-label", "Dashboard auto-refresh interval")
	assertAttrEquals(t, doc, "refresh-now", "aria-label", "Refresh dashboard now")
	assertAttrEquals(t, doc, "event-reset-filters", "aria-label", "Reset event filters")
	assertAttrContains(t, doc, "watches-section", "class", "panel-hidden")
	// Admin-only controls are marked, and hidden from a role that cannot act.
	for _, id := range []string{"event-clear", "event-before"} {
		if el := nodeByID(doc, id); el == nil {
			t.Errorf("shell missing admin control %q", id)
		} else if _, ok := attr(el, "data-admin"); !ok {
			t.Errorf("#%s is not marked data-admin", id)
		}
	}
	cssBundleMustContain(t, "admin-only", "body:not(.can-act)[data-admin]{display:none}")

	if eventGroup := nodeByID(doc, "event-group"); eventGroup != nil {
		if _, checked := attr(eventGroup, "checked"); checked {
			t.Error("#event-group is checked by default")
		}
	} else {
		t.Error("shell missing #event-group")
	}

	for _, spec := range []struct {
		id    string
		label string
	}{
		{"event-clear", "Clear event log"},
		{"simple-confirm-ok", "Confirm action"},
	} {
		el := nodeByID(doc, spec.id)
		if el == nil {
			t.Errorf("shell missing admin button id %q", spec.id)
			continue
		}
		if got, ok := attr(el, "aria-label"); !ok || got != spec.label {
			t.Errorf("#%s aria-label = %q, want %q", spec.id, got, spec.label)
		}
	}
	// The menu's admin actions are named by their own text.
	for id, text := range map[string]string{"state-compact-btn": "Compact state", "reload-btn": "Reload config"} {
		el := nodeByID(doc, id)
		if el == nil {
			t.Errorf("shell missing admin button id %q", id)
			continue
		}
		if got := nodeText(el); got != text {
			t.Errorf("#%s text = %q, want %q", id, got, text)
		}
	}
}
