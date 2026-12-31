const { test, expect } = require("@playwright/test");
const AxeBuilder = require("@axe-core/playwright").default;

const delay = (milliseconds) => new Promise((resolve) => {
  setTimeout(resolve, milliseconds);
});

const services = [
  {
    name: "web", display_name: "Web server", category: "service", enabled: true,
    monitored: true, status: "active", state: "active", can_reload: true,
    uptime_seconds: 7200, fds: 4096,
    buttons: [{ name: "flush-queue", label: "Flush queue" }],
  },
  {
    name: "db", display_name: "Database", category: "service", enabled: true,
    monitored: true, status: "active", state: "started", can_reload: true, fds: 512,
    uptime_seconds: 10800,
    last_event: { time: "2026-07-10T11:59:00Z", kind: "reload", message: "config reloaded" },
  },
  {
    name: "stale", display_name: "Stale binary", category: "service", enabled: true,
    monitored: true, status: "active", state: "restart_required", state_reason: "stale_binary",
    uptime_seconds: 3600, strays: 3,
  },
];

const dashboard = {
  generation: 7,
  services,
  sessions: {
    sources: [
      {
        kind: "ssh", service: "web", state: "partial",
        message: "1 terminal(s) could not be attributed safely",
        issues: [{ user: "root", terminal: "pts/0", pid: 95, start_ticks: 1200, can_close: true, managed_by_logind: true, message: "executable /usr/lib/sshd-session was replaced" }],
      },
      { kind: "ssh", service: "db", state: "available" },
      { kind: "tmux", service: "web", check: "tmux-root", user: "root", state: "available" },
      { kind: "tmux", service: "web", check: "tmux-empty", user: "root", state: "available", can_close_empty: true },
      { kind: "screen", service: "web", check: "screen-root", user: "root", state: "available" },
      { kind: "database", service: "mariadb", check: "alert-if-query-long-running", state: "available" },
      { kind: "database", service: "db", check: "pg-queries", state: "available" },
      { kind: "database", service: "", check: "host-queries", state: "available" },
    ],
    ssh: [{ service: "web", user: "root", terminal: "pts/11", pid: 96, start_ticks: 1234, idle_seconds: 120, can_close: true, memory_ready: true, rss: 1048576, cpu_ready: true, cpu: 1.5, io_ready: true, io_read: 1000, io_write: 250 }],
    terminal: [
      { service: "web", check: "tmux-root", multiplexer: "tmux", user: "root", name: "ops", pids: [201], state: "attached", windows: 2, idle_seconds: 300, has_idle: true, memory_ready: true, rss: 2097152, cpu_ready: true, cpu: 2.5, io_ready: true, io_read: 2000, io_write: 500, identity: "$7:90", can_close: true },
      // screen reports no window count: the row shows the name alone.
      { service: "web", check: "screen-root", multiplexer: "screen", user: "root", name: "16128.pts-0.fixture", pids: [301], state: "attached", idle_seconds: 30, has_idle: true },
      { service: "web", check: "tmux-root", multiplexer: "tmux", user: "root", name: "build", pids: [202, 203], state: "detached", windows: 1, idle_seconds: 60, has_idle: true, memory_ready: true, rss: 524288, cpu_ready: true, cpu: 0, io_ready: true, io_read: 0, io_write: 0, identity: "$8:91", can_close: true },
    ],
    database: [
      {
        service: "mariadb", watch: "alert-if-query-long-running", engine: "mariadb",
        id: 36762377, user: "tac_prod", host: "localhost:45732", database: "tac_prod",
        query_id: 279932773, os_tid: 4102, at: "2026-07-10T12:00:00Z",
        command: "Query", state: "Sending data", elapsed_seconds: 239096,
        query: "SELECT ga.geoare_id, ga.geoare_name, COUNT(*) AS bookings FROM geo_areas ga JOIN bookings b ON b.geoare_id = ga.geoare_id WHERE b.created_at > ? GROUP BY ga.geoare_id",
        truncated: true, long: true, matched: true, alerted: true, identity: "36762377:279932773", can_kill: true,
        cpu_ready: true, cpu: 12.5, cpu_thread: 100, memory_ready: true, rss: 226448,
        io_ready: true, io_read: 1048576, io_write: 65536,
      },
      {
        service: "db", watch: "pg-queries", engine: "postgres",
        id: 4711, user: "reporting", host: "10.0.0.8:51234", database: "analytics",
        os_tid: 4711, at: "2026-07-10T12:00:00Z",
        command: "", state: "active", elapsed_seconds: 12,
        query: "SELECT count(*) FROM events", truncated: false, long: false, identity: "4711:99", can_kill: true,
      },
      {
        service: "", watch: "host-queries", engine: "mysql",
        id: 812, user: "backup", host: "localhost", database: "inventory",
        command: "Query", state: "executing", elapsed_seconds: 45,
        query: "SELECT * FROM parts", truncated: false, long: false, identity: "812:7", can_kill: false,
      },
    ],
  },
  mounts: [{
    name: "data.mount", display_name: "Data", category: "storage", path: "/data",
    mounted: true, state: "active", refcount: 1, blockers: [], can_umount: true,
  }, {
    name: "backup.mount", display_name: "Backup", category: "backup", path: "/backup",
    mounted: true, state: "active", refcount: 0, blockers: [], can_umount: true,
  }],
  notifiers: [
    { name: "ops", type: "slack", enabled: true, summary: "hooks.slack.com", used_by: 2, min_severity: "warning" },
    { name: "everything", type: "ntfy", enabled: true, summary: "ntfy.example.net", used_by: 1, min_severity: "debug" },
  ],
  daemon: { backend: "systemd", hostname: "fixture", host_uptime_seconds: 86400, active_users: 1, sessions: { console: 0, ssh: 3 } },
  daemon_metrics: {
    current: { pid: 4242, fds: 12345, threads: 8, cpu_ready: true, cpu: 1.5, rss: 1048576, io_ready: true, io: 2048 },
  },
  locks: [],
  activity: { errors: 0, last_event_kind: "action" },
  ready: { ready: true, status: "ok", backend: "systemd", services: 2, watches: 1 },
  live: { status: "ok", uptime_seconds: 3600, services: 2, go: "go1.test" },
  monitoring: { monitored: 2, paused: 0, total: 2 },
  host_metrics: [],
};

const watches = [{
  name: "process-queue", display_name: "Process queue", category: "watch",
  scope: "service",
  enabled: true, monitored: true, state: "ok", check_type: "process",
  summary: "2 processes", interval: "1m",
}, {
  name: "raid-md9", display_name: "RAID md9", category: "storage",
  enabled: true, monitored: true, state: "ok", check_type: "raid",
  summary: "raid md9 healthy", interval: "1m",
  metrics: [
    { name: "degraded", band: true, severity: "error", label: "Degraded arrays" },
    { name: "recovering", band: true, severity: "warning", label: "Recovering arrays" },
  ],
  readings: [
    { field: "degraded", label: "Degraded", value: "none", good: true },
    { field: "recovering", label: "Recovering", warning: "recovering" },
  ],
}, {
  name: "db-replication", display_name: "DB replication", category: "database",
  enabled: true, monitored: true, state: "ok", check_type: "replication",
  can_control_replication: true,
  summary: "replication ok: io and sql running, 0s behind, 1.2 GiB pending (source 192.0.2.30)",
  interval: "1m",
  metrics: [
    { name: "io_stopped", band: true, severity: "error", label: "IO thread" },
    { name: "sql_stopped", band: true, severity: "error", label: "SQL thread" },
    { name: "behind_seconds", unit: "s" },
    { name: "pending_bytes", unit: "bytes" },
  ],
  readings: [
    { field: "source_host", label: "Source", value: "192.0.2.30" },
    { field: "io_stopped", label: "IO thread", value: "running", good: true },
    { field: "sql_stopped", label: "SQL thread", value: "running", good: true },
    { field: "behind_seconds", label: "Behind", value: "0 s", number: 0 },
    { field: "pending_bytes", label: "Pending", value: "1.2 GiB", number: 1288490188 },
  ],
}, {
  name: "db-replication-eu", display_name: "DB replication EU", category: "database",
  enabled: true, monitored: true, state: "ok", check_type: "replication",
  summary: "replication ok: io and sql running, 0s behind, 900 B pending (source db01.example)",
  interval: "1m",
  readings: [
    { field: "source_host", label: "Source", value: "db01.example" },
    { field: "io_stopped", label: "IO thread", value: "running", good: true },
    { field: "sql_stopped", label: "SQL thread", value: "running", good: true },
    { field: "behind_seconds", label: "Behind", value: "0 s", number: 0 },
    { field: "pending_bytes", label: "Pending", value: "900 B", number: 900 },
  ],
}, {
  name: "geoip-database-freshness", display_name: "GeoIP database freshness", category: "files",
  enabled: true, monitored: true, state: "ok", check_type: "file", summary_configured: true,
  readings: [
    { field: "path", label: "Path", value: "/usr/share/GeoIP" },
    { field: "age", label: "Age", value: "8mo 1d" },
  ],
  summary: "GeoIP databases are current", interval: "12h",
}, {
  name: "dead-letter", display_name: "Dead letter", category: "files",
  enabled: true, monitored: true, state: "ok", check_type: "file",
  summary: "size threshold clear", interval: "5m",
  metrics: [{ name: "size", band: true, severity: "error", label: "Size threshold" }],
}, {
  name: "host-fds", display_name: "File descriptors", category: "system",
  enabled: true, monitored: true, state: "ok", check_type: "fds",
  summary: "fds 879072 allocated (no kernel limit)", interval: "1m",
  readings: [{ field: "allocated", label: "Allocated", value: "879072" }],
}, {
  name: "net-wan", display_name: "WAN", category: "network",
  enabled: true, monitored: true, state: "ok", check_type: "net", keeps_sla: true,
  metrics: [{ name: "used_pct", unit: "%" }],
  readings: [
    { field: "interface", label: "Interface", value: "eth0" },
    { field: "driver", label: "Driver", value: "ice" },
    { field: "speed", label: "Speed", value: "25000 Mbps" },
    { field: "addresses", label: "Addresses", value: "192.0.2.10, 2001:db8::10" },
    { field: "state", label: "State", value: "up" },
    { field: "errors", label: "Errors total", value: "0 (total 0)" },
  ],
  summary: "wan state up", interval: "30s",
}, {
  name: "icmp-gateway", display_name: "Gateway", category: "network",
  enabled: true, monitored: true, state: "ok", check_type: "icmp",
  summary: "gateway reachable", interval: "30s",
}, {
  name: "dns-upstream", display_name: "Upstream DNS", category: "network",
  enabled: true, monitored: true, state: "stale", sample_state: "stale", check_type: "dns",
  summary: "", interval: "1m", last_checked_at: "2026-07-10T11:57:00Z",
}, {
  name: "firewall-paused", display_name: "Firewall", category: "watch",
  enabled: true, monitored: false, state: "disabled", monitor: "previous", monitor_source: "web",
  monitor_changed_at: "2026-07-10T11:55:00Z", check_type: "firewall_rules", interval: "1m",
  last_checked_at: "2026-07-10T11:54:00Z",
}, {
  name: "legacy-watch", display_name: "Legacy watch", category: "watch",
  enabled: false, monitored: false, state: "disabled", check_type: "process", interval: "1m",
}, {
  name: "storage-data", display_name: "Data volume", category: "storage",
  enabled: true, monitored: true, state: "ok", check_type: "storage",
  storage: { filesystem: "ext4", mount_point: "/data", used_bytes: 10, total_bytes: 100, used_pct: 10 },
  summary: "10% used", interval: "1m",
}, {
  name: "storage-backup", display_name: "Backup volume", category: "storage",
  enabled: true, monitored: true, state: "ok", check_type: "storage",
  storage: { filesystem: "xfs", mount_point: "/backup", used_bytes: 20, total_bytes: 100, used_pct: 20 },
  summary: "20% used", interval: "1m",
}, {
  name: "hdparm-sda", display_name: "Disk speed", category: "storage",
  enabled: true, monitored: true, state: "ok", check_type: "hdparm", can_probe: true,
  probe: { state: "running", started_at: "2026-07-10T12:00:00Z" },
  summary: "hdparm /dev/sda", interval: "6h",
}, {
  name: "hdparm-sdd", display_name: "Backup disk speed", category: "storage",
  enabled: true, monitored: true, state: "warning", check_type: "hdparm",
  readings: [{ field: "warning", label: "Warning", warning: "hdparm /dev/sdd read=0.4 MB/s" }],
  summary: "hdparm /dev/sdd read=0.4 MB/s", interval: "6h",
}, {
  name: "diskio-sdd", display_name: "Backup disk I/O", category: "storage",
  enabled: true, monitored: true, state: "ok", check_type: "diskio",
  readings: [
    { field: "device", label: "Device", value: "sdd" },
    { field: "bus", label: "Bus", value: "usb" },
    { field: "util_pct", label: "Utilization", value: "0%" },
    { field: "read_bytes", label: "Read", value: "0 B/s" },
    { field: "write_bytes", label: "Write", value: "0 B/s" },
    { field: "await_ms", label: "Await", value: "0.0 ms" },
    { field: "read_total_bytes", label: "Read total", value: "12.8 GB" },
    { field: "write_total_bytes", label: "Written total", value: "57 KB" },
  ],
  summary: "diskio sdd idle", interval: "30s",
}, {
  name: "smart-sda", display_name: "Disk health", category: "storage",
  enabled: true, monitored: true, state: "testing", check_type: "smart", can_probe: true,
  readings: [{ field: "device", label: "Device", value: "/dev/sda" }, { field: "device_state", label: "State", value: "testing" }],
  summary: "smart /dev/sda self-test", interval: "1d",
}, {
  name: "smart-sdb", display_name: "Healthy disk health", category: "storage",
  enabled: true, monitored: true, state: "ok", check_type: "smart", can_probe: true,
  readings: [
    { field: "device", label: "Device", value: "/dev/sdb" },
    { field: "bus", label: "Bus", value: "nvme" },
    { field: "health", label: "Health", value: "PASSED" },
    { field: "temperature", label: "temperature", value: "42 °C" },
  ],
  metrics: [{ name: "temperature", unit: "°C" }],
  summary: "smart /dev/sdb health=PASSED", interval: "1d",
}, {
  name: "smart-sdc", display_name: "Verdictless disk health", category: "storage",
  enabled: true, monitored: true, state: "ok", check_type: "smart", can_probe: true,
  readings: [
    { field: "device", label: "Device", value: "/dev/sdc" },
    { field: "health", label: "Health", value: "unknown" },
  ],
  summary: "smart /dev/sdc health=unknown", interval: "1d",
}, {
  name: "smart-sdz", display_name: "Dead disk health", category: "storage",
  enabled: true, monitored: true, state: "missing", check_type: "smart", can_probe: true,
  readings: [
    { field: "error", label: "Error", error: "smart /dev/sdz: device missing" },
    { field: "device", label: "Device", value: "/dev/sdz" },
    { field: "device_state", label: "State", value: "missing" },
    { field: "health", label: "Health", value: "missing" },
  ],
  summary: "smart /dev/sdz: device missing", interval: "1d",
}, {
  name: "unowned-procs", display_name: "Unowned processes", category: "security",
  enabled: true, monitored: true, state: "warning", check_type: "unowned_processes",
  summary: "2 unowned processes", interval: "5m",
  readings: [
    { field: "scanned", label: "Scanned", value: "312" },
    { field: "violation_count", label: "Unowned", value: "2", warning: "2 unowned" },
    { field: "package_db", label: "Package DB", value: "dpkg" },
  ],
  processes: [ // the daemon lists them sorted by pid
    { pid: 310, start_ticks: 1200, user: "root", exe: "/usr/local/sbin/agent", exe_resolved: true, rss: 1048576, reason: "no unit accounts for the process", can_kill: false, kill_reason: "no kill selector authorizes root processes" },
    { pid: 4242, start_ticks: 987654, user: "deploy", exe: "/opt/tools/miner", exe_resolved: true, rss: 52428800, cpu: 97.5, has_cpu: true, reason: "no package owns the executable", can_kill: true },
  ],
}];

const applications = [{
  name: "nginx", display_name: "Nginx", category: "web", state: "ok",
  status: "ok", version: "1.28.0", version_short: "1.28.0",
  keeps_sla: true,
}, {
  name: "postgres", display_name: "PostgreSQL", category: "data", state: "failed",
  status: "error: exit 1", version: "16.3", version_short: "16.3",
}];

const libraries = [{
  name: "openssl", display_name: "OpenSSL", category: "crypto", state: "ok",
  status: "ok", version: "OpenSSL 3.5.1", version_short: "3.5.1",
  binary: "/usr/lib64/libssl.so",
}, {
  name: "zlib", display_name: "zlib", category: "compression", state: "warning",
  status: "version unavailable", version: "1.3.1", version_short: "1.3.1",
  binary: "/usr/lib64/libz.so",
}];

const dashboardFallbackFields = Object.freeze({
  "/api/services": "services",
  "/api/sessions": "sessions",
  "/api/mounts": "mounts",
  "/api/notifiers": "notifiers",
  "/api/daemon": "daemon",
  "/api/daemon/metrics": "daemon_metrics",
  "/api/locks": "locks",
  "/api/activity": "activity",
  "/api/monitoring": "monitoring",
  "/api/host": "host_metrics",
});

function serviceDetail(name) {
  const service = services.find((item) => item.name === name);
  const namedMetrics = [{ name: "users", type: "users", ran: true, ok: true, message: "2 users", metrics: [{ name: "count", unit: "users" }] }];
  return {
    ...service,
    unit: `${name}.service`,
    interval: "30s",
    checks: [{
      name: "latency", type: "http", ran: true, ok: true,
      message: "status 200 from https://internal-gateway.example.intranet:8443/healthz/deep?include=downstream,queue,storage&trace=verbose-diagnostic-identifier-0123456789",
    }, ...namedMetrics, ...(name === "web" ? [{
      // A failure the check itself graded an advisory: a SMART predicate holding
      // under a PASSED verdict reads warn, not fail, and blocks no action.
      name: "smart-sda", type: "smart", ran: true, ok: false, severity: "warning",
      message: "smart /dev/sda health=PASSED; reallocated 4 > 0",
    }] : [])],
    processes: [{
      pid: name === "web" ? 101 : 202, cmdline: [name], user: "root", role: "main", rss: 1048576,
      // 96.25% spread over threads, of which the busiest held 61.5% of one core:
      // max_core must be readable as its own figure, not confused with cpu.
      has_cpu: true, cpu: 96.25, threads: 4, max_core: 61.5, max_core_exact: true,
    }, ...(name === "web" ? [{
      // A resolved worker with a real path renders the truncated command label
      // the phone layout has to fit beside two usage bars.
      pid: 3089414, ppid: 101, exe: "/usr/sbin/webserverd", exe_resolved: true, user: "www", role: "worker",
      cmdline: ["/usr/sbin/webserverd", "--config", "/etc/webserverd/webserverd.conf", "--foreground"],
      rss: 2097152, has_cpu: true, cpu: 3.5, threads: 2, max_core: 3.5, max_core_exact: true,
    }, {
      // A grandchild: the tree indent is part of the command column's width.
      pid: 3089420, ppid: 3089414, exe: "/usr/sbin/webserverd", exe_resolved: true, user: "www", role: "worker",
      cmdline: ["/usr/sbin/webserverd", "--config", "/etc/webserverd/webserverd.conf", "--foreground", "--worker"],
      rss: 1048576, has_cpu: true, cpu: 1.5, threads: 1, max_core: 1.5, max_core_exact: true,
    }] : [])],
    process_totals: {
      count: name === "web" ? 3 : 1, rss: 1048576, io_read: 0, io_write: 0, fds: 5, threads: 1,
      has_cpu: true, cpu: 12.5, cpu_thread: 96.25, num_cpu: 4,
    },
    locks: [], sla: [],
    // The rule names and conditions a real host shows: seven columns of these
    // used to split their words letter by letter on a phone.
    rules: name === "web" ? [
      { name: "restart-if-worker-thread-hot", type: "remediation", action: "restart", condition: "active:restart-if-worker-thread-hot", window: "for 6m", progress: "0s/6m" },
      { name: "restart-on-stale-binary", type: "remediation", action: "restart", condition: "failed:stale-binary", window: "immediate", progress: "0/1" },
      { name: "alert-if-msglog-backlog-high", type: "alert", action: "alert", condition: "active:alert-if-msglog-backlog-high", window: "immediate", progress: "0/1", condition_true: true },
    ] : [],
  };
}

async function mockAPI(page) {
  await page.route("**/readyz**", (route) => route.fulfill({ json: dashboard.ready }));
  await page.route("**/livez**", (route) => route.fulfill({ json: dashboard.live }));
  await page.route("**/api/**", async (route) => {
    const url = new URL(route.request().url());
    const path = url.pathname;
    let body;
    switch (path) {
      case "/api/whoami":
        body = { can_act: true, role: "admin", auth: false };
        break;
      case "/api/dashboard":
        body = dashboard;
        break;
      case "/api/watches":
        body = watches;
        break;
      case "/api/applications":
        body = applications;
        break;
      case "/api/libraries":
        body = libraries;
        break;
      case "/api/stream":
        await route.fulfill({
          status: 200,
          contentType: "text/event-stream",
          body: "retry: 60000\n\n",
        });
        return;
      case "/api/events":
		body = {
		  events: [
		    { id: 2, time: "2026-07-10T12:01:00Z", watch: "disk-root", kind: "firing", severity: "critical", message: "/ used 99.5%" },
		    { id: 1, time: "2026-07-10T12:00:00Z", service: "web", kind: "action", status: "ok", message: "started" },
		  ],
		  has_more: false,
		};
        break;
      default: {
        const dashboardField = dashboardFallbackFields[path];
        const detailMatch = path.match(/^\/api\/services\/([^/]+)$/);
        const eventsMatch = path.match(/^\/api\/services\/([^/]+)\/events$/);
        if (dashboardField) body = dashboard[dashboardField];
        else if (detailMatch) body = serviceDetail(decodeURIComponent(detailMatch[1]));
        else if (eventsMatch) body = [];
        else if (path.endsWith("/sla") && url.searchParams.get("metric")) {
          const now = Date.now();
          // recovering shows one failing bucket so the amber clamp is testable;
          // every other band reads fully OK.
          const failing = url.searchParams.get("metric") === "recovering";
          body = {
            since: url.searchParams.get("since"),
            points: [
              { start: new Date(now - 30 * 60 * 1000).toISOString(), up: 60, total: 60, down_buckets: 0 },
              { start: new Date(now - 5 * 60 * 1000).toISOString(), up: failing ? 20 : 60, total: 60, down_buckets: failing ? 3 : 0 },
            ],
          };
        }
        else if (path.endsWith("/sla")) {
          if (path.startsWith("/api/services/web/") || path.startsWith("/api/services/nginx/")
            || path.startsWith("/api/watches/net-wan/")) {
            const now = Date.now();
            // A check's series is scoped with ?check= and is deliberately
            // distinct from the service's, so the strip cannot be passing by
            // reading the service series for a check.
            const points = url.searchParams.get("check")
              ? [{ start: new Date(now - 10 * 60 * 1000).toISOString(), up: 40, total: 40, down_buckets: 0 }]
              : [
                { start: new Date(now - 30 * 60 * 1000).toISOString(), up: 60, total: 60, down_buckets: 0 },
                { start: new Date(now - 5 * 60 * 1000).toISOString(), up: 30, total: 60, down_buckets: 1 },
              ];
            body = { since: url.searchParams.get("since"), points };
          } else body = { since: url.searchParams.get("since"), points: [] };
        }
        else if (path.startsWith("/api/watches/") && path.endsWith("/metrics")) {
          const now = Date.now();
          body = {
            check: "net", metric: url.searchParams.get("metric"),
            since: url.searchParams.get("since"), unit: "%",
            summary: { count: 2, avg: 12, min: 8, max: 16 },
            points: [
              { start: new Date(now - 20 * 60 * 1000).toISOString(), n: 1, avg: 8, min: 8, max: 8 },
              { start: new Date(now - 5 * 60 * 1000).toISOString(), n: 1, avg: 16, min: 16, max: 16 },
            ],
          };
        }
        else if (path.endsWith("/metrics")) {
          if (url.searchParams.get("metric") === "count") {
            if (path.startsWith("/api/services/db/")) {
              await route.fulfill({ status: 500, contentType: "application/json", body: JSON.stringify({ message: "metric store unavailable" }) });
              return;
            }
            body = {
              check: url.searchParams.get("check"), metric: "count", unit: "users",
              summary: { count: 1, avg: 2, min: 2, max: 2 },
              points: [{ start: new Date().toISOString(), n: 1, avg: 2, min: 2, max: 2 }],
            };
          } else body = { summary: {}, points: [], unit: "ms" };
        }
        else if (path.endsWith("/runtime")) body = { cpu: { points: [], unit: "%" }, memory: { points: [], unit: "bytes" }, io: { points: [], unit: "B/s" } };
        else body = {};
      }
    }
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(body) });
  });
}

const uncaughtPageErrors = new WeakMap();

test.beforeEach(async ({ page }) => {
  const errors = [];
  uncaughtPageErrors.set(page, errors);
  page.on("pageerror", (error) => errors.push(error.message));
  await mockAPI(page);
  await page.goto("/");
  await expect(page.locator("#svc-row-web")).toBeVisible();
  await expect(page.locator("#app-row-postgres")).toBeVisible();
  await expect(page.locator("#library-row-openssl")).toBeVisible();
});

test.afterEach(async ({ page }) => {
  expect(uncaughtPageErrors.get(page) || [], "uncaught browser errors").toEqual([]);
});

for (const width of [1536, 390]) {
  test(`watch alarm silence preserves health and rearms at ${width}px`, async ({ page }) => {
    await page.setViewportSize({ width, height: 960 });
    const watch = {
      name: "alarm-disk", display_name: "Alarm disk", check_type: "storage", enabled: true,
      monitored: true, state: "failed", summary: "Space 95%",
      alarm: { active: true, revision: "incident-1", silenced: false },
    };
    const requests = [];
    await page.route("**/api/watches", (route) => route.fulfill({ json: [watch] }));
    await page.route("**/api/watches/alarm-disk/silence?**", (route) => {
      requests.push(new URL(route.request().url()).searchParams.get("revision"));
      watch.alarm.silenced = true;
      return route.fulfill({ json: { ok: true, message: "alarm silenced until the watch state changes" } });
    });
    await page.reload();
    const row = page.locator("#wat-row-alarm-disk");
    const button = row.locator('[data-watch-action="silence"]');
    await expect(page.locator("#attention")).toContainText("1 watch firing");
    await button.click();
    await expect(row).toContainText("alarm silenced");
    await expect(button).toBeDisabled();
    await expect(page.locator("#attention")).not.toContainText("1 watch firing");
    await expect(row.locator(".target-state")).toHaveText("failed");
    expect(requests).toEqual(["incident-1"]);
    await page.reload();
    await expect(row).toContainText("alarm silenced");
    watch.alarm = { active: true, revision: "incident-2", silenced: false };
    await page.reload();
    await expect(button).toBeEnabled();
    await expect(page.locator("#attention")).toContainText("1 watch firing");
    const accessibility = await new AxeBuilder({ page }).include("#watches-section").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze();
    expect(accessibility.violations).toEqual([]);
  });
}

test("watch alarm buttons explain every unavailable state", async ({ page }) => {
  const cases = [
    { name: "no-alarm", alarm: { active: false }, reason: "no active alarm" },
    { name: "missing-revision", alarm: { active: true }, reason: "alarm state unavailable" },
    { name: "silenced", alarm: { active: true, revision: "current", silenced: true }, reason: "alarm silenced until the watch state changes" },
    { name: "starting", alarm: { active: true, revision: "current" }, state: "starting", reason: "watch is starting" },
    { name: "ready", alarm: { active: true, revision: "current" }, reason: "" },
  ];
  await page.route("**/api/watches", (route) => route.fulfill({ json: cases.map((item) => ({
    name: item.name, check_type: "storage", enabled: true, monitored: true,
    state: item.state || "failed", alarm: item.alarm,
  })) }));
  await page.reload();
  for (const item of cases) {
    const button = page.locator(`#wat-row-${item.name} [data-watch-action="silence"]`);
    if (item.reason) {
      await expect(button).toBeDisabled();
      await expect(button).toHaveAccessibleDescription(item.reason);
    } else {
      await expect(button).toBeEnabled();
    }
  }
});

test("watch monitor buttons explain an in-flight change", async ({ page }) => {
  let release;
  const responseReady = new Promise((resolve) => { release = resolve; });
  await page.route("**/api/watches/process-queue/unmonitor", async (route) => {
    await responseReady;
    await route.fulfill({ json: { ok: true, message: "unmonitored" } });
  });
  const button = page.locator('#wat-row-process-queue [data-watch-action="unmonitor"]');
  try {
    await button.click();
    await expect(button).toBeDisabled();
    await expect(button).toHaveAccessibleDescription("monitoring change is pending");
  } finally {
    release();
  }
  await expect(button).toBeEnabled();
});

// A notification mute asks only for its duration: it never touches the
// service, so it skips the operation confirmation and posts the chosen for.
test("service notification mute posts the chosen duration and unmutes in one click", async ({ page }) => {
  let muted = false;
  const posts = [];
  await serveWeb(page, () => (muted ? { notify_muted_until: "2026-07-10T16:00:00Z", notify_mute_source: "web" } : {}));
  await page.route("**/api/services/web/mute?**", (route) => {
    posts.push(new URL(route.request().url()).search);
    muted = true;
    return route.fulfill({ json: { ok: true } });
  });
  await page.route("**/api/services/web/unmute", (route) => {
    posts.push("unmute");
    muted = false;
    return route.fulfill({ json: { ok: true } });
  });
  await page.reload();

  const dialog = page.locator("#notify-mute-dialog");
  await webButton(page, "mute").click();
  await expect(dialog).toBeVisible();
  await expect(page.locator("#notify-mute-title")).toHaveText("Mute notifications for service Web server?");
  await expect(dialog.getByLabel("1 hour", { exact: true })).toBeChecked();
  const results = await new AxeBuilder({ page })
    .include("#notify-mute-dialog")
    .withTags(["wcag2a", "wcag2aa", "wcag22aa"])
    .analyze();
  expect(results.violations).toEqual([]);
  await dialog.getByRole("button", { name: "Cancel notification mute" }).click();
  await expect(dialog).toBeHidden();
  expect(posts).toEqual([]);

  await webButton(page, "mute").click();
  await dialog.getByLabel("4 hours", { exact: true }).check();
  await dialog.getByRole("button", { name: "Confirm notification mute" }).click();
  await expect.poll(() => posts).toEqual(["?for=4h"]);

  const unmute = webButton(page, "unmute");
  await expect(unmute).toHaveAttribute("aria-pressed", "true");
  await expect(unmute).toHaveAttribute("title", /notifications muted until 2026-07-10 16:00:00 UTC by web/);
  await unmute.click();
  await expect(dialog).toBeHidden();
  await expect.poll(() => posts).toEqual(["?for=4h", "unmute"]);
  await expect(webButton(page, "mute")).toBeVisible();
});

// A notifier mute withholds one channel for the whole host. Its row's speaker
// asks only for the duration, like a service's, and the other notifiers keep
// their own state.
test("notifier mute posts the chosen duration and unmutes in one click", async ({ page }) => {
  let muted = false;
  const posts = [];
  await page.route("**/api/dashboard**", (route) => {
    const body = JSON.parse(JSON.stringify(dashboard));
    if (muted) Object.assign(body.notifiers.find((n) => n.name === "ops"), { notify_muted_until: "2026-07-10T16:00:00Z", notify_mute_source: "web" });
    return route.fulfill({ json: body });
  });
  await page.route("**/api/notifiers/ops/mute?**", (route) => {
    posts.push(new URL(route.request().url()).search);
    muted = true;
    return route.fulfill({ json: { ok: true } });
  });
  await page.route("**/api/notifiers/ops/unmute", (route) => {
    posts.push("unmute");
    muted = false;
    return route.fulfill({ json: { ok: true } });
  });
  await page.reload();

  const row = page.locator("#notifier-rows tr", { hasText: "hooks.slack.com" });
  const button = (action) => row.locator(`[data-notifier-action="${action}"]`);
  const dialog = page.locator("#notify-mute-dialog");
  await expect(row).toContainText("enabled");
  await button("mute").click();
  await expect(dialog).toBeVisible();
  await expect(page.locator("#notify-mute-title")).toHaveText("Mute notifications for notifier ops?");
  await dialog.getByRole("button", { name: "Cancel notification mute" }).click();
  expect(posts).toEqual([]);

  await button("mute").click();
  await dialog.getByLabel("4 hours", { exact: true }).check();
  await dialog.getByRole("button", { name: "Confirm notification mute" }).click();
  await expect.poll(() => posts).toEqual(["?for=4h"]);

  const unmute = button("unmute");
  await expect(unmute).toHaveAttribute("aria-pressed", "true");
  await expect(unmute).toHaveAttribute("title", /Unmute notifier ops; notifications muted until 2026-07-10 16:00:00 UTC by web/);
  await expect(row).toContainText("muted");
  await expect(page.locator('#notifier-rows [data-notifier-action="unmute"]')).toHaveCount(1);
  const results = await new AxeBuilder({ page })
    .include("#notifiers-section")
    .withTags(["wcag2a", "wcag2aa", "wcag22aa"])
    .analyze();
  expect(results.violations).toEqual([]);
  await unmute.click();
  await expect(dialog).toBeHidden();
  await expect.poll(() => posts).toEqual(["?for=4h", "unmute"]);
  await expect(button("mute")).toBeVisible();
  await expect(row).toContainText("enabled");
});

// A service watch muted only through its service follows it: the watch shows
// the mute but cannot lift it.
test("watch notification mute follows its service", async ({ page }) => {
  await page.route("**/api/watches", (route) => route.fulfill({ json: [
    { name: "web:queue", check_type: "process", scope: "service", enabled: true, monitored: true, state: "ok",
      notify_muted_until: "2026-07-10T16:00:00Z", notify_mute_source: "cli", notify_mute_from_service: true },
    { name: "disk-root", check_type: "storage", enabled: true, monitored: true, state: "ok" },
  ] }));
  await page.reload();

  const inherited = page.locator('#wat-row-web\\:queue [data-watch-action="unmute"]');
  await expect(inherited).toBeDisabled();
  await expect(inherited).toHaveAttribute("aria-pressed", "true");
  await expect(inherited).toHaveAccessibleDescription("muted with its service until 2026-07-10 16:00:00 UTC; unmute the service");

  const requests = [];
  await page.route("**/api/watches/disk-root/mute?**", (route) => {
    requests.push(new URL(route.request().url()).search);
    return route.fulfill({ json: { ok: true } });
  });
  await page.locator('#wat-row-disk-root [data-watch-action="mute"]').click();
  await page.locator("#notify-mute-dialog").getByRole("button", { name: "Confirm notification mute" }).click();
  await expect.poll(() => requests).toEqual(["?for=1h"]);
});

test("dashboard passes axe and fits the viewport", async ({ page }) => {
  const results = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "wcag22aa"])
    .analyze();
  expect(results.violations).toEqual([]);

  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
  expect(overflow).toBeLessThanOrEqual(1);
  await expect(page.locator("#target-search")).toBeVisible();
});

// Multi-host operators keep many tabs open; the document title must name the
// short host from GET /api/daemon (fixture here) so tabs stay distinguishable.
// Attention signals count groups; healthy hosts use "Sermo - <host>" alone.
test("browser tab title includes the short hostname", async ({ page }) => {
  await expect(page).toHaveTitle("(4 groups) Sermo - fixture");
  await expect(page.locator("#attention .attn-head")).toHaveText("Needs attention 4 groups");
});

test("console and SSH logins read apart on the Sessions tile, or beside the host without one", async ({ page }) => {
  const logins = "logins: 0 console · 3 SSH";
  const tile = page.locator('#overview .tile[data-open-view="sessions"]');
  await expect(tile.locator(".t-sub")).toHaveText(logins);
  // A phone hides a tile's subtitle; its accessible name still reads it.
  await expect(tile).toHaveAccessibleName(new RegExp(logins));
  await expect(page.locator("#host-status .stat-sessions")).toHaveCount(0);

  // A host with nothing to list in Sessions has no such tile.
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, sessions: {} } }));
  await page.locator("#refresh-now").click();
  await expect(tile).toHaveCount(0);
  await expect(page.locator("#host-status .stat-sessions")).toHaveText(logins);
});

test("attention counts name groups even when only one remains", async ({ page }) => {
  await page.route("**/api/watches", (route) => route.fulfill({ json: [] }));
  await page.route("**/api/applications", (route) => route.fulfill({ json: [] }));
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard, activity: { errors: 1, error_targets: ["web"] },
  } }));
  await page.reload();
  await expect(page.locator("#attention .attn-head")).toHaveText("Needs attention 1 group");
  await expect(page).toHaveTitle("(1 group) Sermo - fixture");
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: dashboard }));
  await page.reload();
  await expect(page.locator("#attention .attn-head")).toHaveCount(0);
  await expect(page).toHaveTitle("Sermo - fixture");
});

test("an attention line shows its target whatever the panel was filtered to", async ({ page }) => {
  const target = page.locator("#wat-row-smart-sdz");
  const storage = page.locator('#watches-section [data-group-name="Storage"]');
  await storage.click();
  await expect(target).toHaveCount(0);
  await page.locator("#watch-category").selectOption("Network");
  await page.locator("#watch-search").fill("wan");
  await expect(page.locator("#watch-count")).toContainText("showing 1 of");

  await page.locator('[data-panel-target="failed-watches"]').click();
  await expect(target).toBeVisible();
  await expect(page.locator("#watch-search")).toHaveValue("");
  await expect(page.locator('#watch-filters [data-filter="failed"]')).toHaveAttribute("aria-pressed", "true");
});

// The daemon encodes an empty list of mounts or notifiers as null.
test("the last lock, mount and notifier leave the page when the daemon lists none", async ({ page }) => {
  let lists = { locks: [{ service: "web", name: "backup", reason: "backup", state: "active", owner_status: "live", blocked_actions: ["restart"] }] };
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, ...lists } }));
  await refreshDashboard(page);
  await expect(page.locator("#locks-rows")).toContainText("backup");
  await expect(page.locator("#attention")).toContainText("1 active lock");

  // Locks that could not be read are left out: the last ones stay.
  lists = { locks: undefined };
  await refreshDashboard(page);
  await expect(page.locator("#err")).toContainText("stale: locks");
  await expect(page.locator("#locks-rows")).toContainText("backup");
  await expect(page.locator("#attention")).toContainText("1 active lock");

  lists = { locks: [], mounts: null, notifiers: null };
  await refreshDashboard(page);
  for (const section of ["locks", "mounts", "notifiers"]) await expect(page.locator(`#${section}-section`)).toBeHidden();
  await expect(page.locator("#attention")).not.toContainText("active lock");
});

test("session filters count rows and distinguish source notices from sessions", async ({ page }) => {
  await expect(page.locator("#sessions-count")).toHaveText("7 · 2 notices");
  await expect(page.locator('#overview [data-open-view="sessions"] .t-value')).toHaveText("7");
  await page.locator('#session-filters [data-filter="ssh"]').click();
  await expect(page.locator("#session-rows tr")).toHaveCount(2);
  await expect(page.locator("#session-count")).toHaveText("showing 2 of 9 rows");
  await page.locator("#session-search").fill("pts/0");
  await expect(page.locator("#session-count")).toHaveText("showing 1 of 9 rows");
  await expect(page.locator("#sessions-count")).toHaveText("7 · 2 notices");
  await page.locator("#session-search").fill("");

  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard, sessions: { sources: [{ kind: "database", state: "unavailable", message: "database unreachable" }] },
  } }));
  await page.reload();
  await expect(page.locator("#sessions-count")).toHaveText("0 · 1 notice");
  await expect(page.locator('#session-filters [data-filter="all"]')).toHaveText("all 1 row");
  await page.locator('#session-filters [data-filter="database"]').click();
  await expect(page.locator("#session-count")).toHaveText("showing 1 of 1 row");
  await expect(page.locator("#db-queries-count")).toHaveText("0 · 1 notice");
  await expect(page.locator("#db-query-rows")).toContainText("database unreachable");
});

test("overview host tiles share percentage, capacity and severity rendering", async ({ page }) => {
  const body = JSON.parse(JSON.stringify(dashboard));
  body.host_metrics = [
    { name: "total_cpu", percent: 12.5, ready: true },
    { name: "total_memory", absolute: 536870912, total: 1073741824, percent: 50, ready: true },
    { name: "total_swap", absolute: 805306368, total: 1073741824, percent: 75, ready: true },
    { name: "load1", absolute: 3.25, total: 2, percent: 162.5, ready: true },
  ];
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.locator("#refresh-now").click();

  // A host tile shows a short label ("CPU") and names itself in full.
  const cpu = page.locator('#overview .tile[aria-label^="Host CPU:"]');
  const memory = page.locator('#overview .tile[aria-label^="Host memory:"]');
  const swap = page.locator('#overview .tile[aria-label^="Host swap:"]');
  const load = page.locator("#overview .tile", { hasText: "Load 1m" });
  await expect(cpu).toContainText("12.5%");
  await expect(memory).toContainText("50%");
  await expect(memory).toContainText("512 MiB used · 512 MiB free");
  await expect(swap).toContainText("75%");
  await expect(swap).toHaveClass(/t-warn/);
  await expect(load).toContainText("3.25");
  await expect(load).toContainText("2 CPUs · 162.5%");
  await expect(load).toHaveClass(/t-crit/);
  await expect(page.locator("#tile-cpu-gauge, #tile-mem-gauge, #tile-swap-gauge, #tile-load-gauge")).toHaveCount(4);
});

test("the section tiles count the current refresh and name what is not active", async ({ page }) => {
  let state = "ok";
  await page.route("**/api/watches", (route) => route.fulfill({ json: [{ ...watches[0], state }] }));
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, services: [
    { ...services[0], state: "monitored" }, { ...services[1], status: "inactive", state: "stopped", monitored: false },
  ] } }));
  await page.reload();
  const tile = (view) => page.locator(`#overview [data-open-view="${view}"]`);
  await expect(tile("services")).toContainText("1 / 2");
  await expect(tile("services")).toContainText("1 not active");
  await expect(tile("watches")).toContainText("quiet");

  state = "failed";
  await refreshDashboard(page);
  await expect(tile("watches")).toContainText("1 firing");
});

// The API drops a zero from the payload, and a rate has no value until its
// second sample: the first is a reading, the second is not.
test("an idle load reads zero and an unmeasured CPU claims no figure", async ({ page }) => {
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, host_metrics: [
    { name: "total_cpu", unit: "%", ready: false },
    { name: "load1", total: 4, ready: true },
  ] } }));
  await page.locator("#refresh-now").click();

  const load = page.locator("#overview .tile", { hasText: "Load 1m" });
  await expect(load).toContainText("4 CPUs · 0%");
  await expect(load.locator(".t-value")).toHaveText("0");
  const cpu = page.locator("#overview .tile", { hasText: "CPU" }).first();
  await expect(cpu.locator(".t-value")).toHaveText("…");
});

// The fixture daemon reports no host metric, so the band ends on one Daemon
// tile: seven tiles, an odd count for the two-row layout.
const overviewTileSections = [
  ["Services", "services-section"],
  ["Watches", "watches-section"],
  ["Mounts", "mounts-section"],
  ["Sessions", "sessions-section"],
  ["Software", "apps-section"],
  ["Events", "events-section"],
  ["Daemon", "daemon-section"],
];

test("the tile band fills whole rows instead of scrolling sideways", async ({ page }) => {
  const tiles = page.locator("#overview .tile");
  await expect(tiles.locator(".t-label")).toHaveText(overviewTileSections.map(([label]) => label));
  const band = await page.locator("#overview").evaluate((element) => {
    const box = element.getBoundingClientRect();
    const rows = new Map();
    for (const tile of element.querySelectorAll(".tile")) {
      const rect = tile.getBoundingClientRect();
      const row = rows.get(Math.round(rect.top)) || [];
      row.push({ left: rect.left, right: rect.right });
      rows.set(Math.round(rect.top), row);
    }
    return {
      left: box.left,
      right: box.right,
      rows: [...rows.values()],
      fits: element.scrollWidth <= element.clientWidth + 1,
    };
  });

  // One row on a wide screen; two on a tablet or a phone, where the odd last
  // tile takes the two columns left so the band stays a rectangle.
  const wide = (page.viewportSize() || {}).width > 1024;
  expect(band.rows.map((row) => row.length)).toEqual(wide ? [7] : [4, 3]);
  for (const row of band.rows) {
    expect(Math.abs(row[0].left - band.left)).toBeLessThanOrEqual(1);
    expect(Math.abs(row[row.length - 1].right - band.right)).toBeLessThanOrEqual(1);
  }
  expect(band.fits).toBe(true);
  expect(await horizontalOverflow(page)).toBeLessThanOrEqual(1);
});

test("every section with content is on the page and a tile scrolls to its own", async ({ page }) => {
  const shown = () => page.locator("main > details.panel").evaluateAll((panels) =>
    panels.filter((panel) => panel.getClientRects().length > 0).map((panel) => panel.id));
  const sections = [
    "sessions-section", "services-section", "watches-section", "mounts-section", "apps-section",
    "libraries-section", "events-section", "notifiers-section", "daemon-section",
  ];
  expect(await shown()).toEqual(sections);

  // A tile also opens a panel the operator had collapsed.
  await page.locator("#services-section > summary").click();
  await expect(page.locator("#services-section")).not.toHaveAttribute("open");

  for (const [label, id] of overviewTileSections) {
    const section = page.locator(`#${id}`);
    await page.locator("#overview .tile", { hasText: label }).click();
    await expect(section).toHaveAttribute("open");
    // The scroll is smooth: it rests with the section at its scroll margin, or
    // with the page at its end when the section is too low to reach it.
    await expect.poll(() => section.evaluate((element) => {
      const doc = document.documentElement;
      const top = element.getBoundingClientRect().top;
      return Math.abs(top - parseFloat(getComputedStyle(element).scrollMarginTop)) <= 1
        || doc.scrollTop + doc.clientHeight >= doc.scrollHeight - 1;
    }), { message: `${label} tile scrolls to #${id}`, intervals: [50] }).toBe(true);
    const place = await section.evaluate((element) => ({
      top: element.getBoundingClientRect().top,
      bar: document.querySelector("#topbar").getBoundingClientRect().bottom,
      viewport: window.innerHeight,
    }));
    expect(place.top, `#${id} starts under the sticky bar`).toBeGreaterThanOrEqual(place.bar);
    expect(place.top, `#${id} starts inside the viewport`).toBeLessThan(place.viewport);
    expect(await shown(), `${label} tile hides no section`).toEqual(sections);
  }
});

test("single-choice filters stay hidden", async ({ page }) => {
  await expect(page.locator("#svc-category")).toBeHidden();
  await expect(page.locator("#app-category")).toBeVisible();
  await expect(page.locator("#library-category")).toBeVisible();
  await expect(page.locator("#watch-category")).toBeVisible();
});

test("inventory panels group by their meaningful type", async ({ page }) => {
  // Storage (raid-md9) · Network · System · service-scoped: grouping follows
  // the check-type family, not the category label.
  await expect(page.locator("#watch-rows .group-row")).toHaveCount(4);
  await expect(page.locator("#wat-row-process-queue .watch-scope")).toHaveText("service");
  // Host scope is the panel default and is not repeated after every name.
  await expect(page.locator("#wat-row-storage-data .watch-scope")).toHaveCount(0);
  await page.locator("#mount-group-toggle").click();
  await expect(page.locator("#mount-rows .group-row")).toHaveCount(2);
  await page.locator('#watch-rows [data-group-name="Network"]').click();
  await expect(page.locator("#wat-row-icmp-gateway")).toBeHidden();
  await expect(page.locator("#wat-row-firewall-paused")).toBeHidden();
});

test("a search neither ungroups a panel nor reopens its groups", async ({ page }) => {
  const mountGroups = page.locator("#mount-rows .group-row");
  await page.locator("#mount-group-toggle").click();
  await expect(mountGroups).toHaveCount(2);
  await page.locator("#mount-search").fill("backup");
  await expect(mountGroups).toHaveCount(1);
  await page.locator("#mount-search").fill("");
  await expect(mountGroups).toHaveCount(2);

  const network = page.locator('#watch-rows [data-group-name="Network"]');
  await network.click();
  await expect(network).toHaveAttribute("aria-expanded", "false");
  await page.locator("#watch-search").fill("raid");
  await expect(network).toHaveCount(0);
  await page.locator("#watch-search").fill("");
  await expect(network).toHaveAttribute("aria-expanded", "false");
});

test("inventories keep category grouping without redundant columns", async ({ page }) => {
  await page.setViewportSize({ width: 1536, height: 960 });
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard, services: services.map((s) => ({ ...s, category: s.name === "web" ? "web" : "data" })),
  } }));
  await page.reload();
  for (const [section, prefix] of [["services", "svc"], ["mounts", "mount"], ["apps", "app"], ["libraries", "library"]]) {
    const panel = page.locator(`#${section}-section`);
    const category = panel.locator('th[data-col="category"]');
    const rows = panel.locator(`tbody > tr[id^="${prefix}-row-"]`);
    // An empty page has no category column either, nor rows to compare below.
    await expect(rows.first()).toBeVisible();
    if (section === "apps") await expect(category).toBeVisible();
    else await expect(panel.locator('[data-col="category"]')).toHaveCount(0);
    const columns = await panel.locator("thead th").count();
    for (const row of await rows.all()) {
      await expect(row.locator(":scope > td")).toHaveCount(columns);
    }
    await page.locator(`#${prefix}-group-toggle`).click();
    await expect(panel.locator(".group-row")).toHaveCount(2);
    await expect(category).toBeHidden();
    await expect(panel.locator('td[data-col="category"]:visible')).toHaveCount(0);
    await page.reload();
    await expect(category).toBeHidden();
    await page.locator(`#${prefix}-group-toggle`).click();
    if (section === "apps") {
      await expect(category).toBeVisible();
      await expect(panel.locator('td[data-col="category"]:visible')).not.toHaveCount(0);
    } else {
      await expect(panel.locator('[data-col="category"]')).toHaveCount(0);
    }
  }
});

test("empty metric panels show one explanation each", async ({ page }) => {
  await page.locator("#svc-row-web .row-toggle").click();
  const empty = page.locator(".metric-panel").filter({ hasText: "No data yet for this window." });
  await expect(empty).toHaveCount(7);
  for (const panel of await empty.all()) {
    await expect(panel.getByText("No data yet for this window.", { exact: true })).toHaveCount(1);
  }
  await expect(page.locator('[data-service-metric-name="count"]')).toContainText("avg 2 users");
});

test("a running manual probe keeps health visible and disables a duplicate", async ({ page }) => {
  const row = page.locator("#wat-row-hdparm-sda");
  await expect(row).toContainText("checking");
  await expect(row).toContainText("previously ok");
  const probe = row.locator('[data-watch-action="probe"]');
  await expect(probe).toBeDisabled();
  await expect(probe).toHaveAttribute("aria-describedby", "wat-hdparm-sda-probe-hint");
  await expect(page.locator("#wat-hdparm-sda-probe-hint")).toHaveText("manual probe is already running");
  await expect(row.locator("[data-probe-started-at]")).toBeVisible();
});

test("an advisory watch reads amber and never red", async ({ page }) => {
  const row = page.locator("#wat-row-hdparm-sdd");
  await expect(row).toHaveClass(/row-warning/);
  // The whole point of the severity grade: a warning must never borrow the
  // colour an outage owns.
  await expect(row).not.toHaveClass(/row-failing/);
  await expect(row.locator(".state-warning")).toHaveText("warning");

  await page.locator('#watch-filters [data-filter="warning"]').click();
  await expect(row).toBeVisible();
  await expect(page.locator("#wat-row-hdparm-sda")).toBeHidden();
});

test("an idle disk still reports what it has ever moved", async ({ page }) => {
  const row = page.locator("#wat-row-diskio-sdd");
  // The rate columns are all zero — that is honest, and on its own it is also
  // indistinguishable from a disk nothing ever touches.
  await expect(row).toContainText("0 B/s");
  // The cumulative totals are what tell the two apart.
  await expect(row).toContainText("12.8 GB");
  await expect(row).toContainText("57 KB");
  // And the bus explains why this one sleeps in the first place.
  await expect(row).toContainText("usb");
});

// A pulled USB disk is two findings, and each row says its own half: the device
// that is no longer connected, and the filesystem it left mounted.
test("usb and stale mount watches name the device and the mount left behind", async ({ page }) => {
  const added = [{
    name: "usb-ups", display_name: "UPS", category: "hardware",
    enabled: true, monitored: true, state: "ok", check_type: "usb",
    readings: [
      { field: "device", label: "Device", value: "051d:0002" },
      { field: "model", label: "Model", value: "American Power Conversion Back-UPS" },
      { field: "serial_number", label: "Serial", value: "4B1234P56789" },
      { field: "bus_port", label: "USB port", value: "1-4" },
      { field: "count", label: "USB devices", value: "2" },
    ],
    summary: "USB device 051d:0002 connected at 1-4", interval: "1m",
  }, {
    name: "usb-backup-disk", display_name: "Backup disk", category: "hardware",
    enabled: true, monitored: true, state: "failed", check_type: "usb",
    readings: [
      { field: "count", label: "USB devices", value: "1" },
      { field: "connected", label: "Connected instead", value: "051d:0002 American Power Conversion Back-UPS" },
    ],
    summary: "no USB device 0480:a00c connected (1 other device(s))", interval: "1m",
  }, {
    name: "stale-mounts", display_name: "Stale mounts", category: "storage",
    enabled: true, monitored: true, state: "failed", check_type: "stale_mounts",
    readings: [
      { field: "count", label: "Count", value: "1" },
      { field: "mounts", label: "Stale mounts", value: "/misc/backup (ext4 on /dev/sdc1)" },
    ],
    summary: "1 stale mount(s): /misc/backup (ext4 on /dev/sdc1)", interval: "1m",
  }];
  await page.route("**/api/watches", (route) => route.fulfill({ json: [...watches, ...added] }));
  await page.reload();

  const ups = page.locator("#wat-row-usb-ups");
  for (const cell of ["051d:0002", "American Power Conversion Back-UPS", "4B1234P56789", "1-4"]) {
    await expect(ups).toContainText(cell);
  }
  // The missing device has no identity to show; its detail says what is plugged in.
  const disk = page.locator("#wat-row-usb-backup-disk");
  await expect(disk).toHaveClass(/row-failing/);
  await disk.locator(".row-toggle").click();
  await expect(page.locator('[id="exp-wat:usb-backup-disk"]')).toContainText("Connected instead");

  const stale = page.locator("#wat-row-stale-mounts");
  await expect(stale).toContainText("/misc/backup (ext4 on /dev/sdc1)");
  // It belongs with the disks, not with the system watches the USB rows sit in.
  await page.locator('#watch-rows [data-group-name="Storage"]').click();
  await expect(stale).toBeHidden();
  await expect(ups).toBeVisible();
});

test("stale watch samples are visible and filterable", async ({ page }) => {
  const row = page.locator("#wat-row-dns-upstream");
  await expect(row).toContainText("stale");
  await expect(row).toHaveClass(/row-warning/);
  await expect(row.locator(".watch-sample-note")).toHaveText("stale");

  await page.locator('#watch-filters [data-filter="stale"]').click();
  await expect(row).toBeVisible();
  await expect(page.locator("#wat-row-net-wan")).toBeHidden();
});

test("stale binary has a distinct restart-required state and visible reason", async ({ page }) => {
  const row = page.locator("#svc-row-stale");
  const service = row.locator('[data-col="name"]');
  const state = row.locator('[data-col="state"]');
  await expect(state).toContainText("restart required");
  await expect(state.locator(".state-reason")).toHaveCount(0);
  await expect(service.locator(".svc-state-note")).toHaveText("binary replaced on disk");
  await expect(row).toHaveClass(/row-warning/);

  await row.locator(".row-toggle").click();
  const detail = page.locator('[data-service-detail="stale"]');
  const reason = detail.locator(".runtime-grid .state-reason");
  await expect(reason).toHaveText("binary replaced on disk");
  const badgeBox = await detail.locator(".runtime-grid .target-state").first().boundingBox();
  const reasonBox = await reason.boundingBox();
  expect(reasonBox.y).toBeGreaterThanOrEqual(badgeBox.y + badgeBox.height);
});

test("stale libraries explain the restart without claiming a replaced executable", async ({ page }) => {
  const body = JSON.parse(JSON.stringify(dashboard));
  body.services.find((service) => service.name === "stale").state_reason = "stale_libraries";
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.locator("#refresh-now").click();
  const row = page.locator("#svc-row-stale");
  await expect(row).toContainText("restart required");
  await expect(row.locator(".svc-state-note")).toHaveText("libraries replaced on disk");
  await expect(row).toHaveClass(/row-warning/);
});

test("a planned restart is listed apart from the ones that need attention", async ({ page }) => {
  const body = JSON.parse(JSON.stringify(dashboard));
  const stale = body.services.find((service) => service.name === "stale");
  stale.state = "maintenance_pending";
  stale.restart_pending_since = "2026-07-01T12:00:00Z";
  Object.assign(body.services.find((service) => service.name === "db"), {
    state: "restart_waiting", state_reason: "stale_libraries", restart_held_by: "packages are changing",
  });
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.locator("#refresh-now").click();

  const planned = page.locator("#svc-row-stale");
  await expect(planned.locator('[data-col="state"]')).toContainText("maintenance pending");
  await expect(planned.locator(".svc-state-note")).toContainText("binary replaced on disk · ");
  await expect(planned.locator(".svc-state-note [data-clock-since]")).toHaveAttribute("data-clock-since", "2026-07-01T12:00:00Z");
  await expect(planned).not.toHaveClass(/row-warning/);

  const waiting = page.locator("#svc-row-db");
  await expect(waiting.locator('[data-col="state"]')).toContainText("restart waiting");
  await expect(waiting.locator(".svc-state-note")).toHaveText("held: packages are changing");
  await expect(waiting).not.toHaveClass(/row-warning/);

  await page.locator('#svc-filters [data-filter="maintenance_pending"]').click();
  await expect(planned).toBeVisible();
  await expect(waiting).toBeHidden();
  const results = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze();
  expect(results.violations).toEqual([]);
});

// splitWordsIn lists the words (4+ characters) inside selector that a narrow
// column broke across two line boxes. Truncated cells, headings, buttons and
// screen-reader tables are excluded: they are clipped or hidden on purpose.
async function splitWordsIn(page, selector) {
  return page.locator(selector).evaluate((root) => {
    const out = [];
    const walker = document.createTreeWalker(root, NodeFilter.SHOW_TEXT);
    for (let node = walker.nextNode(); node; node = walker.nextNode()) {
      const el = node.parentElement;
      if (!el || el.getClientRects().length === 0 || el.closest(".truncate, .visually-hidden, thead, button")) continue;
      const words = /[A-Za-z0-9./-]{4,}/g;
      let match;
      while ((match = words.exec(node.textContent))) {
        const range = document.createRange();
        range.setStart(node, match.index);
        range.setEnd(node, match.index + match[0].length);
        if (range.getClientRects().length > 1) out.push(match[0]);
      }
    }
    return out;
  });
}

test("phone session rows keep their words whole", async ({ page }) => {
  await page.setViewportSize({ width: 412, height: 915 });
  await page.locator("#sessions-section").scrollIntoViewIfNeeded();
  // A path in a note may wrap after one of its slashes, which is a normal line
  // break, not a split word.
  const split = await splitWordsIn(page, "#sessions-section .sessions-table");
  expect(split.filter((token) => !token.includes("/"))).toEqual([]);
  const scrollWidth = await page.evaluate(() => document.documentElement.scrollWidth);
  expect(scrollWidth).toBeLessThanOrEqual(page.viewportSize().width);
});

// A PID is not something a phone acts on, and the close button names the
// session it closes, so the column goes and the table still fits the device.
test("phone session rows hide the PID column", async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== "mobile", "phone layout only");
  const sessions = page.getByRole("table", { name: "Current SSH, tmux, screen and SMB sessions" });
  await expect(sessions.locator("thead th", { hasText: "PID" })).toBeHidden();
  await expect(sessions.locator("thead th", { hasText: "Session" })).toBeVisible();
  const scrollWidth = await page.evaluate(() => document.documentElement.scrollWidth);
  expect(scrollWidth).toBeLessThanOrEqual(page.viewportSize().width);
});

// Every session close button is one icon on every device; what it closes is
// its accessible name and its tooltip, so the column stays narrow without
// losing the words a screen reader or a hover needs.
// A tmux session lists its window count under its name; screen reports none,
// and the cell used to fill the gap with a dash that read as a value.
test("a screen session shows its name without a placeholder dash", async ({ page }) => {
  const sessions = page.getByRole("table", { name: "Current SSH, tmux, screen and SMB sessions" });
  const screenRow = sessions.locator("tr", { hasText: "16128.pts-0.fixture" });
  await expect(screenRow.locator("td").nth(2)).toHaveText("16128.pts-0.fixture");
  await expect(screenRow.locator("td").nth(2).locator(".muted")).toHaveCount(0);
  const tmuxRow = sessions.locator("tr", { hasText: "ops" }).first();
  await expect(tmuxRow.locator("td").nth(2)).toContainText("2 windows");
});

test("session close buttons are labelled icons", async ({ page }) => {
  const sessions = page.getByRole("table", { name: "Current SSH, tmux, screen and SMB sessions" });
  const closers = sessions.locator("[data-ssh-session-close], [data-terminal-session-close], [data-empty-session-close]");
  await expect(closers.first()).toBeVisible();
  const buttons = await closers.evaluateAll((els) => els.map((el) => ({
    icon: el.classList.contains("icon-btn"), text: el.textContent.trim(), label: el.getAttribute("aria-label"), title: el.getAttribute("title"),
  })));
  expect(buttons.length).toBeGreaterThan(1);
  for (const b of buttons) {
    expect(b.icon).toBe(true);
    expect(b.text).toBe("✕");
    expect(b.label).toMatch(/^Close /);
    expect(b.title).toBe(b.label);
  }
  await expect(sessions.getByRole("button", { name: "Close SSH session pts/11 of root" })).toBeVisible();
});

test("phone mount rows keep their words whole", async ({ page }) => {
  await page.setViewportSize({ width: 412, height: 915 });
  await page.locator("#mounts-section").scrollIntoViewIfNeeded();
  const headings = await page.locator("#mounts-section .mount-table thead th").evaluateAll((cells) =>
    cells.filter((th) => th.getClientRects().length > 0).map((th) => th.textContent.trim()).filter(Boolean));
  expect(headings).toEqual(["Name", "Path", "State", "Actions"]);
  expect(await splitWordsIn(page, "#mounts-section .mount-table")).toEqual([]);
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow).toBe(0);
});

test("phone watch rows keep device, path and address tokens whole", async ({ page }) => {
  await page.setViewportSize({ width: 412, height: 915 });
  await page.locator("#watches-section").scrollIntoViewIfNeeded();
  // Devices, addresses and short values stay whole; only a token longer than
  // the room a phone can spare (a long path) may still break inside.
  const split = await splitWordsIn(page, "#watches-section");
  expect(split.filter((token) => token.length <= 12)).toEqual([]);
  // Against the device width, not clientWidth: under mobile emulation the
  // layout viewport grows with an overflowing document and hides it.
  const scrollWidth = await page.evaluate(() => document.documentElement.scrollWidth);
  expect(scrollWidth).toBeLessThanOrEqual(page.viewportSize().width);
});

// Typed watch tables sit in groups inside one cell of the watches table, so
// their minimum width used to become the page's: a storage usage bar or a long
// state pill widened the document a few seconds after load, once the watches
// rendered, and every panel shifted sideways on a phone.
test("phone watch groups never widen the page", async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== "mobile", "phone layout only");
  await page.locator("#watches-section").scrollIntoViewIfNeeded();
  const box = await page.evaluate(() => {
    const section = document.querySelector("#watches-section").getBoundingClientRect();
    const groups = [...document.querySelectorAll("#watches-section .watch-type-group")];
    return {
      scrollWidth: document.documentElement.scrollWidth,
      tablesPastSection: [...document.querySelectorAll("#watches-section table")].filter((t) => t.getBoundingClientRect().right > section.right + 1).length,
      groupsScrolling: groups.filter((g) => g.scrollWidth > g.clientWidth + 1).length,
      groups: groups.length,
    };
  });
  expect(box.groups).toBeGreaterThan(0);
  expect(box.scrollWidth).toBeLessThanOrEqual(page.viewportSize().width);
  expect(box.tablesPastSection).toBe(0);
  // The phone rules make every fixture table fit outright; the group's own
  // scroll stays a last resort.
  expect(box.groupsScrolling).toBe(0);
});

test("expanded check rows keep their identifiers whole on a desktop", async ({ page }) => {
  await page.locator("#svc-row-web .row-toggle").click();
  await expect(page.locator("#services-section .service-detail")).toBeVisible();
  expect(await splitWordsIn(page, "#services-section .detail-checks-table")).toEqual([]);
});

test("application rows keep their last activity inside a cell", async ({ page }) => {
  // The activity value used to land directly in the <tr>, so the browser
  // rendered it in an anonymous cell outside the row's highlight and beyond
  // the expansion's colspan.
  const tags = await page.locator("#app-row-nginx > *").evaluateAll((cells) => cells.map((cell) => cell.tagName));
  expect(tags).toEqual(["TD", "TD", "TD", "TD", "TD"]);
  await page.locator("#apps-section .row-toggle").first().click();
  const widths = await page.evaluate(() => {
    const row = document.querySelector("#app-row-nginx").getBoundingClientRect();
    const expansion = document.querySelector("#apps-section .exp-row > td").getBoundingClientRect();
    return { row: Math.round(row.width), expansion: Math.round(expansion.width) };
  });
  expect(widths.expansion).toBe(widths.row);
});

test("row expansions use one heading size", async ({ page }) => {
  await page.locator("#apps-section .row-toggle").first().click();
  const sizes = await page.locator("#apps-section .exp-row").evaluate((row) => {
    const size = (el) => el && parseFloat(getComputedStyle(el).fontSize);
    const headings = [...row.querySelectorAll("h2, h3")];
    return { availability: size(headings.find((h) => h.textContent.startsWith("Availability"))), events: size(headings.find((h) => h.textContent.startsWith("Recent events"))) };
  });
  expect(sizes.availability).toBe(sizes.events);
});

test("expanded detail tables keep their headers in flow", async ({ page }) => {
  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator("#services-section .service-detail");
  await expect(detail).toBeVisible();
  // The section table's own header is sticky; a nested table's header scrolls
  // away with its row and never pins itself under the top bar.
  await expect(page.locator("#services-section .services-table > thead > tr > th").first()).toHaveCSS("position", "sticky");
  const nested = await detail.locator("table thead th").evaluateAll((cells) =>
    cells.map((th) => getComputedStyle(th).position));
  expect(nested.length).toBeGreaterThan(0);
  expect(nested.every((position) => position === "static")).toBe(true);

  await page.setViewportSize({ width: 412, height: 915 });
  // Fixed phone columns hold every nested heading inside its own cell instead
  // of clipping it against the next one ("NAMI STAT TTL ..."). Screen-reader
  // tables are visually collapsed on purpose and stay out of the measurement.
  const clipped = await detail.locator("table:not(.visually-hidden) thead th").evaluateAll((cells) => cells.filter((th) => {
    const range = document.createRange();
    range.selectNodeContents(th);
    const text = range.getBoundingClientRect();
    const cell = th.getBoundingClientRect();
    return text.right > cell.right + 1;
  }).map((th) => th.textContent));
  expect(clipped).toEqual([]);
});

test("phone service diagnostics open with the keyboard and remain readable", async ({ page }) => {
  await page.setViewportSize({ width: 390, height: 844 });
  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator("#services-section .service-detail");
  const checks = detail.locator('[data-detail-section="checks"]');
  const rules = detail.locator('[data-detail-section="rules"]');
  await expect(detail).toBeVisible();
  await expect(checks.locator("summary")).toBeVisible();
  await expect(rules.locator("summary")).toBeVisible();
  await expect(checks).toHaveJSProperty("open", false);
  await expect(rules).toHaveJSProperty("open", false);
  await checks.locator("summary").press("Enter");
  await rules.locator("summary").press("Space");
  await expect(checks.getByRole("table", { name: "Service checks" })).toBeVisible();
  await expect(checks).toContainText("smart /dev/sda health=PASSED; reallocated 4 > 0");
  await expect(rules.getByRole("table", { name: "Remediation rules" })).toBeVisible();
  await expect(rules.getByText("restart-if-worker-thread-hot", { exact: true })).toBeVisible();
  await expect(rules.locator(".rule-field-label:visible")).toHaveCount(18);
  await expect(detail.locator("h2", { hasText: "Named locks" })).toBeVisible();
  const visibleHeadings = (table) => detail.locator(`${table} thead th`).evaluateAll((cells) =>
    cells.filter((th) => th.getClientRects().length > 0).map((th) => th.textContent.trim()));
  expect(await visibleHeadings(".detail-checks-table")).toEqual(["Check", "State", "Message"]);
  expect(await visibleHeadings(".detail-locks-table")).toEqual(["Name", "State", "Owner", "Reason", "Actions"]);
  for (const width of [360, 390, 412]) {
    await page.setViewportSize({ width, height: 915 });
    expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(width);
    const overflow = await detail.evaluate((element) => element.scrollWidth - element.clientWidth);
    expect(overflow).toBeLessThanOrEqual(1);
  }
  const audit = await new AxeBuilder({ page }).withTags(["wcag2a", "wcag2aa", "wcag22aa"]).analyze();
  expect(audit.violations).toEqual([]);

  await page.route("**/api/services/web", (route) => route.fulfill({ json: {
    ...serviceDetail("web"), checks: [{ name: "health", type: "http", ran: true, ok: true, message: "refreshed diagnostic" }],
  } }));
  await page.locator("#refresh-now").click();
  await expect(checks).toContainText("refreshed diagnostic");
  await expect(checks).toHaveJSProperty("open", true);
  await expect(rules).toHaveJSProperty("open", true);

  await page.setViewportSize({ width: 1280, height: 900 });
  await expect(checks.locator(".detail-checks-table")).toBeVisible();
  await expect(rules.locator(".rule-field-label:visible")).toHaveCount(0);
  await expect(rules.getByRole("columnheader", { name: "Condition" })).toBeVisible();
});

test("desktop service diagnostics start open and preserve a closed disclosure on refresh", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator("#services-section .service-detail");
  const checks = detail.locator('[data-detail-section="checks"]');
  const rules = detail.locator('[data-detail-section="rules"]');
  await expect(checks).toHaveJSProperty("open", true);
  await expect(rules).toHaveJSProperty("open", true);
  await rules.locator("summary").click();
  await page.route("**/api/services/web", (route) => route.fulfill({ json: {
    ...serviceDetail("web"), checks: [{ name: "health", type: "http", ran: true, ok: true, message: "refreshed diagnostic" }],
  } }));
  await page.locator("#refresh-now").click();
  await expect(checks).toContainText("refreshed diagnostic");
  await expect(rules).toHaveJSProperty("open", false);
});

test("invalid application configuration stays a visible warning", async ({ page }) => {
  const body = JSON.parse(JSON.stringify(dashboard));
  const service = body.services.find((item) => item.name === "db");
  service.state = "warning";
  service.state_reason = "configuration_invalid";
  service.check_health = "warning";
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.locator("#refresh-now").click();

  const row = page.locator("#svc-row-db");
  await expect(row).toHaveClass(/row-warning/);
  await expect(row.locator('[data-col="state"]')).toContainText("warning");
  await expect(row.locator('[data-col="state"] .state-reason')).toHaveCount(0);
  await expect(row.locator('[data-col="name"] .svc-state-note')).toHaveText("configuration invalid");
});

test("a configuration test warning is not called invalid", async ({ page }) => {
  const body = JSON.parse(JSON.stringify(dashboard));
  const service = body.services.find((item) => item.name === "db");
  service.state = "warning";
  service.state_reason = "configuration_warning";
  service.check_health = "warning";
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.locator("#refresh-now").click();

  await expect(page.locator("#svc-row-db td").nth(0).locator(".svc-state-note")).toHaveText("configuration warning");
});

test("a check whose program misses a library is a warning that names it", async ({ page }) => {
  const body = JSON.parse(JSON.stringify(dashboard));
  const service = body.services.find((item) => item.name === "db");
  service.state = "warning";
  service.state_reason = "check_library_missing";
  service.check_health = "warning";
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.locator("#refresh-now").click();

  const row = page.locator("#svc-row-db");
  await expect(row).toHaveClass(/row-warning/);
  await expect(row.locator('[data-col="state"]')).toContainText("warning");
  await expect(row.locator('[data-col="name"] .svc-state-note')).toHaveText("check program missing a library");
});

test("a warning says whether a check fails or no process was found", async ({ page }) => {
  const warning = { state: "warning", observability_missing: ["service processes"] };
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, services: [
    { ...services[0], ...warning, check_health: "warning" }, { ...services[1], ...warning, check_health: "ok" },
  ] } }));
  await refreshDashboard(page);
  await expect(page.locator("#svc-row-web .svc-state-note")).toHaveText("advisory check failing");
  await expect(page.locator("#svc-row-db .svc-state-note")).toHaveText("no process attributed");
});

test("service warning reason sits below the service instead of widening State", async ({ page }) => {
  await page.route("**/api/dashboard**", async (route) => {
    const body = JSON.parse(JSON.stringify(dashboard));
    body.services.push({
      // A long identity squeezes the State column on a phone, which is where a
      // pill or a reason used to split inside a word.
      name: "degraded", display_name: "Degraded workload with a fairly long display name", category: "service", enabled: true,
      monitored: true, status: "failed", state: "warning", state_reason: "failed_unit_live_process",
      uptime_seconds: 1800,
    });
    await route.fulfill({ json: body });
  });
  await page.reload();

  const row = page.locator("#svc-row-degraded");
  const serviceCell = row.locator('[data-col="name"]');
  const stateCell = row.locator('[data-col="state"]');
  const note = serviceCell.locator(".svc-state-note");
  await expect(page.locator("#svc-row-web .svc-state-note")).toHaveCount(0);
  await expect(stateCell.locator(".target-state")).toHaveText("warning");
  await expect(stateCell.locator(".state-reason")).toHaveCount(0);
  await expect(note).toHaveText("init unit failed; workload healthy");

  const positions = await serviceCell.evaluate((cell) => {
    const main = cell.querySelector(".svc-main").getBoundingClientRect();
    const message = cell.querySelector(".svc-state-note").getBoundingClientRect();
    return { mainBottom: main.bottom, messageTop: message.top };
  });
  expect(positions.messageTop).toBeGreaterThanOrEqual(positions.mainBottom);

  await page.setViewportSize({ width: 412, height: 915 });
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow).toBe(0);
  // Narrow cells wrap the reason and the state pill between words: no word is
  // split across two line boxes.
  const wordsIntact = await page.evaluate(() => {
    const intact = (el) => {
      const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
      for (let node = walker.nextNode(); node; node = walker.nextNode()) {
        const words = /\S+/g;
        let match;
        while ((match = words.exec(node.textContent))) {
          const range = document.createRange();
          range.setStart(node, match.index);
          range.setEnd(node, match.index + match[0].length);
          if (range.getClientRects().length > 1) return false;
        }
      }
      return true;
    };
    return {
      note: intact(document.querySelector("#svc-row-degraded .svc-state-note")),
      badge: intact(document.querySelector("#svc-row-stale .target-state")),
    };
  });
  expect(wordsIntact).toEqual({ note: true, badge: true });
});

test("activity and completed checks show live ages with exact timestamp tooltips", async ({ page }) => {
  const now = new Date("2026-07-12T12:00:00Z");
  await page.clock.setFixedTime(now);
  const older = "2026-07-10T09:00:00Z";
  let recent = "2026-07-12T11:58:00Z";
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard, services: services.map((s) => ({
      ...s, last_event: { time: s.name === "web" ? older : (s.name === "db" ? recent : "invalid"), kind: "reload", message: "config reloaded" },
    })),
  } }));
  await page.route("**/api/applications", (route) => route.fulfill({ json: applications.map((app) => ({
    ...app, ...(app.name === "nginx" ? { last_event: { time: older, kind: "check" } } : {}),
  })) }));
  await page.route("**/api/watches", (route) => route.fulfill({ json: watches.map((w) => ({
    ...w, ...(w.name === "dns-upstream" ? { last_activity: older, last_checked_at: recent } : {}),
  })) }));
  await page.reload();
  await page.locator("#menu-toggle").click();
  await page.locator("#refresh-select").selectOption("0");
  await page.locator("#menu-toggle").click();

  const serviceAge = page.locator('#svc-row-db [data-col="last"] .activity-time');
  await expect(serviceAge).toHaveText("2m");
  await expect(serviceAge).toHaveAttribute("aria-label", "2026-07-12 11:58:00 UTC · Reload");
  await expect(page.locator('#svc-row-db [data-col="last"] .event-cell')).toHaveAttribute("title", /2026-07-12 11:58:00 UTC.*local.*config reloaded/);
  await expect(page.locator('#svc-row-web [data-col="last"]')).toHaveText("2d 3h");
  await expect(page.locator('#app-row-nginx [data-col="last"]')).toHaveText("2d 3h");
  await expect(page.locator('#app-row-postgres [data-col="last"]')).toHaveText("—");
  await expect(page.locator('#svc-row-stale [data-col="last"]')).toHaveText("—");
  const watch = page.locator("#wat-row-dns-upstream");
  await expect(watch.locator(`[data-clock-since="${older}"]`)).toHaveText("2d 3h");
  await expect(watch.locator(`[data-clock-since="${recent}"]`)).toHaveText("2m");
  await expect(watch.locator(".watch-sample-note")).toHaveText("stale");

  let requests = 0;
  page.on("request", (request) => { if (new URL(request.url()).pathname.startsWith("/api/")) requests++; });
  await page.clock.setFixedTime(new Date(now.getTime() + 61000));
  await expect(serviceAge).toHaveText("3m 1s");
  await expect(watch.locator(`[data-clock-since="${recent}"]`)).toHaveText("3m 1s");
  expect(requests).toBe(0);

  // A new sample must still replace a cell after its clock has changed the DOM.
  recent = "2026-07-12T12:01:00Z";
  await page.locator("#refresh-now").click();
  await expect(serviceAge).toHaveText("1s");
  await expect(watch.locator(`[data-clock-since="${recent}"]`)).toHaveText("1s");
});

test("a watch shows the last check once as an age and the next as a date and countdown", async ({ page }) => {
  const now = Date.now();
  const timed = watches.map((w) => (w.name === "process-queue"
    ? { ...w, last_checked_at: new Date(now - 7200 * 1000).toISOString(), next_check_at: new Date(now + (86400 + 30) * 1000).toISOString() }
    : w));
  await page.route("**/api/watches", (route) => route.fulfill({ json: timed }));
  await page.reload();
  await page.locator("#wat-row-process-queue .row-toggle").click();
  const detail = page.locator('[id="exp-wat:process-queue"]');
  await expect(detail).toContainText("Next check");
  await expect(detail).toContainText(new Date(now + (86400 + 30) * 1000).toISOString().slice(0, 10));
  const countdown = detail.locator("[data-clock-until]");
  await expect(countdown).toHaveText(/^in 1d ([1-9]|[12]\d|30)s$/);
  await expect(detail.locator(".activity-time[data-clock-since]")).toHaveText("2h");
  const shown = await countdown.textContent();
  await expect(countdown).not.toHaveText(shown || "");
});

test("paused monitoring is distinct from disabled configuration", async ({ page }) => {
  const paused = page.locator("#wat-row-firewall-paused");
  await expect(paused.locator(".target-state")).toHaveText("monitoring paused");
  await expect(paused).toContainText("via web UI");
  // Badge, source and time each take their own line.
  expect(await paused.innerHTML()).toMatch(/<br><span class="muted">(<!--[^>]*-->)?via web UI<br>/);

  await paused.locator(".row-toggle").click();
  const detail = page.locator('[id="exp-wat:firewall-paused"]');
  await expect(detail).toContainText("Monitoring");
  expect(await detail.innerHTML()).toMatch(/<br><span class="muted">(<!--[^>]*-->)?via web UI<br>/);
  await expect(detail).toContainText("Configured monitor");
  await expect(detail).toContainText("previous");
  await expect(detail).toContainText("Last checked");

  const disabled = page.locator("#wat-row-legacy-watch");
  await expect(disabled.locator(".target-state")).toHaveText("disabled in config");
  await expect(disabled.getByText("disabled in config", { exact: true })).toHaveCount(1);
  await expect(disabled.locator(".actions button")).toHaveCount(0);

  await page.locator('#watch-filters [data-filter="disabled"]').click();
  await expect(paused).toBeVisible();
  await expect(disabled).toBeVisible();
  await expect(page.locator("#wat-row-net-wan")).toBeHidden();
});

test("a SMART self-test remains the device state after its start command returns", async ({ page }) => {
  const row = page.locator("#wat-row-smart-sda");
  await expect(row).toContainText("testing");
  await expect(row).not.toContainText("checking");
  await expect(row.locator(".state-testing")).toBeVisible();
});

test("SMART health is read in smartctl's own words, so a PASSED drive is not painted as failing", async ({ page }) => {
  const row = page.locator("#wat-row-smart-sdb");
  // The Health column is one of the ones the tablet-width rules in styles.css
  // hide, so assert the class the cell maps its verdict to rather than its
  // visibility: the colour is the point, and it is what a wide viewport shows.
  await expect(row.locator(".ok")).toHaveText("PASSED");
  await expect(row.locator(".bad")).toHaveCount(0);

  // A drive that answered without a verdict is not a failing drive: it takes the
  // same warning colour an unknown backend status does.
  const verdictless = page.locator("#wat-row-smart-sdc");
  await expect(verdictless.locator(".unknown")).toHaveText("unknown");
  await expect(verdictless.locator(".bad")).toHaveCount(0);
});

test("a SMART device graphs only the indicators it publishes", async ({ page }) => {
  const series = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname === "/api/watches/smart-sdb/metrics" && url.searchParams.get("metric") === "temperature";
  });
  await page.locator("#wat-row-smart-sdb .row-toggle").click();
  await series;

  const detail = page.locator('[id="exp-wat:smart-sdb"]');
  await expect(detail.locator('[data-watch-metric="temperature"]')).toBeVisible();
  await expect(detail.locator("[data-watch-metric]")).toHaveCount(1);
  await expect(detail).not.toContainText("No data yet for this window.");
});

test("a device that stopped answering reads as missing, not as a blank health cell", async ({ page }) => {
  const row = page.locator("#wat-row-smart-sdz");
  await expect(row.locator(".state-missing")).toBeVisible();
  await expect(row.locator(".state-missing")).toHaveText("missing");
  // The health column must name the fault instead of falling back to the em
  // dash a check with no reading shows. The temperature, wear and power-on
  // columns keep theirs: a dead drive genuinely reports no numbers.
  await expect(row.locator(".bad")).toHaveText("missing");
  // A missing device is a failure, so the row carries the same highlight a
  // failing watch does.
  await expect(row).toHaveClass(/row-failing/);
});

test("failed watch filter includes missing devices", async ({ page }) => {
  await page.locator('#watch-filters [data-filter="failed"]').click();
  await expect(page.locator('#watch-filters [data-filter="failed"]')).toHaveClass(/f-active/);
  await expect(page.locator("#wat-row-smart-sdz")).toBeVisible();
  await expect(page.locator("#wat-row-storage-data")).toBeHidden();
});

// The control offers only the values the listed watches have, so a selection
// none of them has would filter with no way to undo it.
test("a filesystem filter never outlives the filesystems it can choose", async ({ page }) => {
  const filter = page.locator('[data-watch-type-filter="storage"]');
  const data = page.locator("#wat-row-storage-data");
  await filter.selectOption("xfs");
  await expect(data).toHaveCount(0);

  await page.locator("#watch-search").fill("data volume");
  await expect(data).toBeVisible();
  await page.locator("#watch-search").fill("");
  await expect(data).toHaveCount(0);
  await expect(filter).toHaveValue("xfs");

  // The global search shows its target whatever is filtered.
  await page.locator("#target-search").fill("watch: storage-data");
  await page.locator("#target-search").press("Enter");
  await expect(data).toBeVisible();
  await expect(filter).toHaveValue("all");
});

test("a failed mount unit has its own filter chip", async ({ page }) => {
  const broken = { name: "broken.mount", display_name: "Broken", category: "storage", path: "/broken", mounted: false, state: "error", message: "mountinfo unreadable", can_umount: true };
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, mounts: [...dashboard.mounts, broken] } }));
  await page.locator("#refresh-now").click();
  await expect(page.locator('#overview .tile[data-open-view="mounts"]')).toHaveAccessibleName(/1 in error/);
  await page.locator('#mount-filters [data-filter="error"]').click();
  await expect(page.locator("#mount-count")).toHaveText("showing 1 of 3");
  await expect(page.locator("#mounts-section")).toContainText("/broken");
});

// The API drops zeros from the payload, so a missing figure beside a sampled
// capacity is a measured zero. The volume holds blocks reserved for root, which
// df's percentage, and the check's, leave out.
test("a full volume and an empty table read zero, not unknown", async ({ page }) => {
  await page.route("**/api/watches", (route) => route.fulfill({ json: [
    { name: "full", check_type: "storage", enabled: true, monitored: true, state: "failed",
      storage: { path: "/full", mounted: true, mount_point: "/full", filesystem: "ext4", used_bytes: 973, total_bytes: 1024, used_pct: 100, inodes_total: 10, inodes_free: 10 } },
    { name: "conntrack", check_type: "conntrack", enabled: true, monitored: true, state: "ok",
      meter: { kind: "conntrack", used_pct: 0, max: 262144 } },
  ] }));
  await page.locator("#refresh-now").click();
  await expect(page.locator("#wat-row-full")).toContainText("100%");
  await page.locator("#wat-row-full .row-toggle").click();
  const detail = page.locator('[id="exp-wat:full"]');
  await expect(detail).toContainText("0 B (0%)");
  await expect(detail).toContainText("0 used / 10 total (0% used)");
  await expect(page.locator('#wat-row-conntrack [data-watch-type-column="count"]')).toHaveText("0");
});

test("active service filter isolates the active state", async ({ page }) => {
  await page.locator('#svc-filters [data-filter="active"]').click();
  await expect(page.locator('#svc-filters [data-filter="active"]')).toHaveClass(/f-active/);
  await expect(page.locator("#svc-row-web")).toBeVisible();
  await expect(page.locator("#svc-row-db")).toBeHidden();
  await expect(page.locator("#svc-row-stale")).toBeHidden();
});

test("global search opens a service and exposes individual actions", async ({ page }) => {
  await page.locator("#target-search").fill("service: db");
  await page.locator("#target-search").press("Enter");

  const row = page.locator("#svc-row-db");
  await expect(row).toBeVisible();
  await expect(page.locator('[data-service-detail="db"]')).toBeVisible();
  await expect(row.locator('[data-service-action="reload"]')).toBeVisible();
  await expect(row.locator('[data-service-action="unmonitor"]')).toBeVisible();
});

// Each lifecycle action keeps its hue on the glyph. The power button follows
// the action it shows: an inactive service's power button posts restart but
// draws start, and reads green.
test("service lifecycle buttons color start, stop, restart and reload", async ({ page }) => {
  const tokenColor = (token) => page.evaluate((name) => {
    const probe = document.createElement("span");
    probe.style.color = `var(${name})`;
    document.body.append(probe);
    const color = getComputedStyle(probe).color;
    probe.remove();
    return color;
  }, token);
  const colorOf = (locator) => locator.evaluate((el) => getComputedStyle(el).color);

  await expect(webButton(page, "stop")).toBeVisible();
  expect(await colorOf(webButton(page, "stop"))).toBe(await tokenColor("--crit"));
  expect(await colorOf(webButton(page, "restart"))).toBe(await tokenColor("--restart"));
  expect(await colorOf(webButton(page, "reload"))).toBe(await tokenColor("--info"));

  await serveWeb(page, { status: "inactive", state: "stopped" });
  await page.reload();
  const power = webButton(page, "restart");
  await expect(power).toHaveAttribute("aria-label", "Start service Web server");
  expect(await colorOf(power)).toBe(await tokenColor("--ok"));
});

test("failed services prioritize restart and keep repair as a manual fallback", async ({ page }) => {
  await page.route("**/api/services/failed-repair", async (route) => {
    await route.fulfill({ json: {
      name: "failed-repair", display_name: "Failed repair", category: "service", enabled: true,
      monitored: true, status: "failed", state: "failed", can_reload: false,
      also_apply: ["db"], unit: "failed-repair.service", checks: [], processes: [], locks: [], rules: [], sla: [],
    } });
  });
  await page.route("**/api/dashboard**", async (route) => {
    const body = JSON.parse(JSON.stringify(dashboard));
    body.services.push({
      name: "failed-repair", display_name: "Failed repair", category: "service", enabled: true,
      monitored: true, status: "failed", state: "failed", can_reload: false,
      also_apply: ["db"],
    });
    await route.fulfill({ json: body });
  });
  await page.reload();

  const row = page.locator("#svc-row-failed-repair");
  await expect(row).toBeVisible();
  const actions = row.locator("[data-service-action]");
  const rendered = await actions.evaluateAll((buttons) => buttons.map((button) => button.dataset.serviceAction));
  expect(rendered[0]).toBe("restart");
  expect(rendered.filter((action) => action === "restart")).toHaveLength(1);
  expect(rendered[rendered.length - 1]).toBe("repair");
  await expect(row.locator('[data-service-action="restart"]')).toHaveAttribute("aria-label", "Restart service Failed repair");

  const repair = row.locator('[data-service-action="repair"]');
  await expect(repair).toHaveAttribute("aria-label", "Repair residual service state Failed repair");
  await repair.click();
  await expect(page.locator("#action-confirm")).toBeVisible();
  await expect(page.locator("#confirm-body")).toContainText("manual recovery for a failed or inactive service");
  await expect(page.locator("#confirm-no-cascade-wrap")).toBeHidden();
  await page.keyboard.press("Escape");
});

test("VM pause is one toggle and a paused VM row reads in its own colour", async ({ page }) => {
  const vm = (name, status, state) => ({
    name, display_name: `VM ${name}`, category: "virtual-machine", backend: "libvirt", unit: name,
    enabled: true, monitored: status === "active", status, state, can_reload: false, can_pause: true,
  });
  await page.route("**/api/services/vm-run", async (route) => {
    await route.fulfill({ json: { ...vm("vm-run", "active", "monitored"), checks: [], processes: [], locks: [], rules: [], sla: [] } });
  });
  await page.route("**/api/dashboard**", async (route) => {
    const body = JSON.parse(JSON.stringify(dashboard));
    body.services.push(vm("vm-run", "active", "monitored"), vm("vm-paused", "paused", "paused"));
    await route.fulfill({ json: body });
  });
  await page.reload();

  const running = page.locator("#svc-row-vm-run");
  const paused = page.locator("#svc-row-vm-paused");
  await expect(paused).toHaveClass(/row-paused/);
  await expect(running).not.toHaveClass(/row-paused/);
  await expect(paused.locator(".state-paused")).toHaveText("paused");

  // One button per row: the same pause icon, latched while paused.
  const pause = running.locator(".suspend-btn");
  const resume = paused.locator(".suspend-btn");
  await expect(pause).toHaveCount(1);
  await expect(resume).toHaveCount(1);
  await expect(pause.locator("svg")).toHaveCount(1);
  await expect(resume.locator("svg")).toHaveCount(1);
  await expect(pause).toHaveAttribute("aria-pressed", "false");
  await expect(pause).toHaveAttribute("data-service-action", "pause");
  await expect(pause).toHaveAttribute("aria-label", "Pause service VM vm-run");
  await expect(resume).toHaveAttribute("aria-pressed", "true");
  await expect(resume).toHaveAttribute("data-service-action", "resume");
  await expect(resume).toHaveAttribute("aria-label", "Resume service VM vm-paused");
  // Only a service the API marks can_pause (VM domain, container) gets the toggle.
  await expect(page.locator("#svc-row-web .suspend-btn")).toHaveCount(0);

  await pause.click();
  await expect(page.locator("#action-confirm")).toBeVisible();
  await expect(page.locator("#confirm-body")).toContainText("freezes the VM or container in place");
  await page.keyboard.press("Escape");
});

test("stop confirms without offering engine preflight", async ({ page }) => {
  await page.locator('#svc-row-web [data-service-action="stop"]').click();
  await expect(page.locator("#action-confirm")).toBeVisible();
  await expect(page.locator("#confirm-body")).toContainText("will not start the service again");
  await expect(page.locator("#confirm-preflight-btn")).toBeDisabled();
  await expect(page.locator("#confirm-preflight-hint")).toHaveText("preflight not available for this action");
  await page.keyboard.press("Escape");
});

// Button marks reflect current forecasts; recorded failures remain in history
// and immediate operation feedback without looking like current blockers.
const selectorsMessage = "active service has no process matching configured exact exe/user selectors";

// serveWeb answers the dashboard and the web service detail with fields merged
// into the web service; a function is read on every request, so a test can
// change what the next poll sees.
async function serveWeb(page, fields) {
  const current = () => (typeof fields === "function" ? fields() : fields);
  await page.route("**/api/dashboard**", (route) => {
    const body = JSON.parse(JSON.stringify(dashboard));
    Object.assign(body.services.find((s) => s.name === "web"), current());
    return route.fulfill({ json: body });
  });
  await page.route("**/api/services/web", (route) => route.fulfill({ json: { ...serviceDetail("web"), ...current() } }));
}

// serveExtraService adds one service to the dashboard; a function is read on
// every request, and one that returns null leaves the service out.
async function serveExtraService(page, service) {
  await page.route("**/api/dashboard**", (route) => {
    const body = JSON.parse(JSON.stringify(dashboard));
    const extra = typeof service === "function" ? service() : service;
    if (extra) body.services.push(extra);
    return route.fulfill({ json: body });
  });
}

function serviceButton(page, name, action) {
  return page.locator(`#svc-row-${name} [data-service-action="${action}"]`);
}

function webButton(page, action) {
  return serviceButton(page, "web", action);
}

function webOperation(id, status, message, action = "restart") {
  return {
    id, time: new Date(Date.now() - 5 * 60 * 1000).toISOString(), service: "web",
    kind: status === "blocked" ? "suppressed" : "action", action, status, message,
  };
}

async function confirmWebRestart(page) {
  await webButton(page, "restart").click();
  await expect(page.locator("#action-confirm")).toBeVisible();
  await page.locator("#confirm-action-btn").click();
}

async function horizontalOverflow(page) {
  return page.evaluate(() => document.documentElement.scrollWidth - window.innerWidth);
}

async function refreshDashboard(page) {
  const response = page.waitForResponse((res) => new URL(res.url()).pathname === "/api/dashboard");
  await page.locator("#refresh-now").click();
  await response;
  await page.evaluate(() => new Promise((resolve) => { requestAnimationFrame(() => resolve()); }));
}

for (const category of ["service", "docker"]) {
  test(`an inactive ${category} shows Start while dispatching restart`, async ({ page }) => {
    let status = "inactive";
    await serveWeb(page, () => ({ category, status, state: status === "inactive" ? "stopped" : "started", monitored: false, also_apply: ["db"] }));
    await page.reload();

    const power = webButton(page, "restart");
    await expect(power).toHaveAttribute("aria-label", "Start service Web server");
    await expect(power).toHaveAttribute("title", "Start service Web server; also applies to: db");
    await expect(power.locator("svg polygon")).toHaveCount(1);
    await expect(power).toBeEnabled();
    await expect(webButton(page, "start")).toHaveCount(0);
    const results = await new AxeBuilder({ page })
      .include("#svc-row-web")
      .withTags(["wcag2a", "wcag2aa", "wcag22aa"])
      .analyze();
    expect(results.violations).toEqual([]);
    expect(await horizontalOverflow(page)).toBeLessThanOrEqual(1);

    await power.click();
    await expect(page.locator("#action-confirm")).toBeVisible();
    const request = page.waitForRequest((req) => req.method() === "POST" && new URL(req.url()).pathname === "/api/services/web/restart");
    await page.locator("#confirm-action-btn").click();
    await request;

    status = "active";
    await page.reload();
    await expect(webButton(page, "stop")).toHaveAttribute("aria-label", "Stop service Web server");
    await expect(power).toHaveAttribute("aria-label", "Restart service Web server");
    await expect(power.locator("svg polygon")).toHaveCount(0);
  });
}

test("a blocked restart stays in feedback and history without marking the button", async ({ page }, testInfo) => {
  let outcome = null;
  await serveWeb(page, () => ({ last_operation: outcome }));
  await page.route("**/api/services/web/restart**", async (route) => {
    outcome = { ...webOperation(41, "blocked", selectorsMessage), time: new Date().toISOString() };
    await route.fulfill({ status: 409, json: { ok: false, status: "blocked", message: selectorsMessage } });
  });
  await confirmWebRestart(page);

  await expect(page.locator("#err")).toHaveClass(/status-warn/);
  await expect(page.locator("#err")).toContainText(`restart web blocked: ${selectorsMessage}`);
  await expect(page.locator("#op-live .op-dot")).toHaveClass(/blocked/);
  await expect(page.locator("#op-live")).toContainText("blocked");
  await expect(page.locator("#svc-web-busy")).toContainText("restart blocked");
  await expect(page.locator("#svc-web-busy")).toHaveClass(/inactive/);

  const restart = webButton(page, "restart");
  await expect(restart).not.toHaveClass(/outcome-/);
  await expect(restart).toBeEnabled();
  await expect(webButton(page, "stop")).not.toHaveClass(/outcome-/);
  await page.locator("#svc-row-web .row-toggle").click();
  const history = page.locator('[data-service-detail="web"] .operation-history');
  await expect(history.locator("summary")).toContainText("Restart blocked");
  await expect(history).not.toHaveAttribute("open");
  await history.locator("summary").click();
  await expect(history.getByText(selectorsMessage, { exact: true })).toBeVisible();

  const results = await new AxeBuilder({ page })
    .include("#svc-row-web")
    .include('[data-service-detail="web"]')
    .withTags(["wcag2a", "wcag2aa", "wcag22aa"])
    .analyze();
  expect(results.violations).toEqual([]);
  expect(await horizontalOverflow(page)).toBeLessThanOrEqual(1);
  if (testInfo.project.name === "mobile") {
    await page.setViewportSize({ width: 400, height: 915 });
    expect(await horizontalOverflow(page)).toBeLessThanOrEqual(1);
  }

  await refreshDashboard(page);
  await expect(restart).not.toHaveClass(/outcome-/);
  await expect(history).toHaveAttribute("open", "");
});

test("a restart that left orphans reports failure without a persistent button mark", async ({ page }) => {
  const message = "residual process 4242 (/usr/sbin/webserverd, www) survived the stop";
  let outcome = null;
  await serveWeb(page, () => ({ last_operation: outcome }));
  await page.route("**/api/services/web/restart**", async (route) => {
    outcome = webOperation(42, "orphan_processes", message);
    await route.fulfill({ status: 409, json: { ok: false, status: "orphan_processes", message } });
  });
  await confirmWebRestart(page);

  await expect(page.locator("#err")).toHaveClass(/status-err/);
  await expect(page.locator("#err")).toContainText(`restart web: ${message}`);
  await expect(page.locator("#op-live .op-dot")).toHaveClass(/failed/);
  await expect(page.locator("#svc-web-busy")).toHaveClass(/bad/);

  const restart = webButton(page, "restart");
  await expect(restart).not.toHaveClass(/outcome-/);
  await expect(restart.locator(".outcome-badge")).toHaveCount(0);
  await page.locator("#svc-row-web .row-toggle").click();
  const history = page.locator(".operation-history");
  await expect(history.locator("summary")).toContainText("Restart failed");
  await history.locator("summary").click();
  await expect(history).toContainText("Recorded result: orphan_processes");
  await expect(history.getByText(message, { exact: true })).toBeVisible();
});

test("a newer successful operation replaces the historical result", async ({ page }) => {
  let outcome = webOperation(43, "blocked", selectorsMessage);
  await serveWeb(page, () => ({ last_operation: outcome }));
  await page.reload();
  const restart = webButton(page, "restart");
  await expect(restart).not.toHaveClass(/outcome-/);
  await page.locator("#svc-row-web .row-toggle").click();
  await expect(page.locator(".operation-history summary")).toContainText("Restart blocked");

  outcome = { ...webOperation(44, "ok", "restarted"), time: new Date().toISOString() };
  await refreshDashboard(page);
  await expect(restart).not.toHaveClass(/outcome-/);
  await expect(page.locator("#svc-row-web .outcome-badge")).toHaveCount(0);
  await expect(page.locator("#svc-web-restart-outcome")).toHaveCount(0);
  await expect(page.locator(".operation-history summary")).toContainText("Restart completed");
  await expect(page.locator(".operation-history")).not.toContainText(selectorsMessage);
});

test("a historical stop failure does not mark a different power action", async ({ page }) => {
  await serveWeb(page, {
    status: "failed", state: "failed",
    last_operation: webOperation(45, "postflight_failed", "unit did not stop in time", "stop"),
  });
  await page.reload();
  await expect(webButton(page, "restart")).not.toHaveClass(/outcome-/);
  await expect(page.locator("#svc-row-web .outcome-badge")).toHaveCount(0);
  await page.locator("#svc-row-web .row-toggle").click();
  await expect(page.locator(".operation-history summary")).toContainText("Stop failed");
});

test("an operation forecast marks only the restart a running service shows", async ({ page }) => {
  await serveWeb(page, { operation_forecast: [
    { action: "restart", status: "blocked", message: selectorsMessage },
    { action: "start", status: "blocked", message: selectorsMessage },
  ] });
  await page.reload();

  await expect(webButton(page, "restart")).toHaveClass(/outcome-blocked/);
  await expect(page.locator("#svc-web-restart-outcome")).toHaveText(`Restart would be blocked: ${selectorsMessage}`);
  await expect(webButton(page, "stop")).not.toHaveClass(/outcome-/);
  await expect(page.locator("#svc-row-web .outcome-badge")).toHaveCount(1);

  await page.locator("#svc-row-web .row-toggle").click();
  await expect(page.locator('[data-service-detail="web"] .runtime-grid')).toContainText(`Restart, start would be blocked: ${selectorsMessage}`);
});

test("forecast entries mark each action with its own outcome and reason", async ({ page }) => {
  const replaced = "service process runs a binary replaced on disk; restart it to verify the new one";
  await serveWeb(page, { operation_forecast: [
    { action: "restart", status: "blocked", message: selectorsMessage },
    { action: "start", status: "blocked", message: selectorsMessage },
    { action: "reload", status: "failed", message: replaced },
  ] });
  await page.reload();

  const restart = webButton(page, "restart");
  const reload = webButton(page, "reload");
  await expect(restart).toHaveClass(/outcome-blocked/);
  await expect(restart.locator(".outcome-badge")).toHaveText("!");
  await expect(reload).toHaveClass(/outcome-failed/);
  await expect(reload.locator(".outcome-badge")).toHaveText("✕");
  await expect(reload).toBeEnabled();
  await expect(page.locator("#svc-web-reload-outcome")).toHaveText(`Reload would fail: ${replaced}`);
  await expect(reload).toHaveAttribute("aria-describedby", /svc-web-reload-outcome/);
  await expect(webButton(page, "stop")).not.toHaveClass(/outcome-/);
  await expect(page.locator("#svc-row-web .outcome-badge")).toHaveCount(2);

  await page.locator("#svc-row-web .row-toggle").click();
  const grid = page.locator('[data-service-detail="web"] .runtime-grid');
  await expect(grid.locator(".inactive", { hasText: `Restart, start would be blocked: ${selectorsMessage}` })).toHaveCount(1);
  await expect(grid.locator(".bad", { hasText: `Reload would fail: ${replaced}` })).toHaveCount(1);
});

test("current forecasts override historical failures and clear independently", async ({ page }) => {
  const last_operation = webOperation(46, "failed", "old restart failure");
  await serveWeb(page, { last_operation, operation_forecast: [
    { action: "restart", status: "blocked", message: selectorsMessage },
  ] });
  await page.reload();
  await expect(webButton(page, "restart")).toHaveClass(/outcome-blocked/);
  await expect(webButton(page, "restart")).not.toHaveClass(/outcome-failed/);
  await expect(page.locator("#svc-web-restart-outcome")).toHaveText(`Restart would be blocked: ${selectorsMessage}`);

  await serveWeb(page, { last_operation, operation_forecast: [] });
  await refreshDashboard(page);
  await expect(webButton(page, "restart")).not.toHaveClass(/outcome-/);
  await expect(page.locator("#svc-row-web .outcome-badge")).toHaveCount(0);
  await page.locator("#svc-row-web .row-toggle").click();
  await expect(page.locator(".operation-history summary")).toContainText("Restart failed");
});

test("reduced motion keeps the outcome mark without the pulse", async ({ page }) => {
  await page.emulateMedia({ reducedMotion: "reduce" });
  await serveWeb(page, { operation_forecast: [{ action: "restart", status: "blocked", message: selectorsMessage }] });
  const pulse = page.evaluate(() => new Promise((resolve) => {
    document.addEventListener("animationend", (e) => {
      if (e.animationName === "outcome-pulse") resolve(e.elapsedTime);
    });
  }));
  await refreshDashboard(page);

  // The pulse ran, cut to nothing, and left the steady ring and badge.
  expect(await pulse).toBeLessThan(0.01);
  const restart = webButton(page, "restart");
  await expect(restart).toHaveClass(/outcome-blocked/);
  await expect(restart).not.toHaveClass(/outcome-pulse/);
  await expect(restart.locator(".outcome-badge")).toBeVisible();
  expect(await restart.evaluate((el) => getComputedStyle(el).boxShadow)).toContain("inset");
});

test("a recovered service keeps the historical failure separate from its controls", async ({ page }) => {
  await serveWeb(page, {
    last_operation: webOperation(47, "failed", selectorsMessage),
    last_event: { id: 48, time: new Date().toISOString(), kind: "recovered", rule: "restart-on-stale-binary", severity: "warning" },
  });
  await page.reload();

  const restart = webButton(page, "restart");
  await expect(restart).not.toHaveClass(/outcome-/);
  await refreshDashboard(page);
  await expect(restart).not.toHaveClass(/outcome-/);
  await page.locator("#svc-row-web .row-toggle").click();
  const grid = page.locator('[data-service-detail="web"] .runtime-grid');
  await expect(grid).toContainText("Last operation (history)");
  const history = grid.locator(".operation-history");
  await expect(history.locator("summary")).toContainText("Restart failed");
  await expect(history.locator(".bad, .inactive, .activity-crit, .activity-warn")).toHaveCount(0);
  await history.locator("summary").click();
  await expect(history.getByText(selectorsMessage, { exact: true })).toBeVisible();
});

test("a service a later snapshot adds keeps its initial forecast still and pulses a changed one", async ({ page }) => {
  let late = null;
  await serveExtraService(page, () => late);
  // The first snapshot (beforeEach) had no such service; a config reload adds
  // it already carrying a forecast before this page saw it.
  late = {
    name: "late", display_name: "Late service", category: "service", enabled: true,
    monitored: true, status: "active", state: "active",
    operation_forecast: [{ action: "restart", status: "blocked", message: selectorsMessage }],
  };
  await refreshDashboard(page);
  const restart = serviceButton(page, "late", "restart");
  await expect(restart).toHaveClass(/outcome-blocked/);
  await expect(restart.locator(".outcome-badge")).toHaveText("!");
  expect(await restart.getAttribute("class")).not.toMatch(/outcome-pulse/);

  late = { ...late, operation_forecast: [{ action: "restart", status: "blocked", message: "current identity cannot be verified" }] };
  await refreshDashboard(page);
  await expect(restart).toHaveClass(/outcome-pulse/);
});

test("a historical resume failure does not recolor the paused toggle", async ({ page }) => {
  await serveExtraService(page, {
    name: "vm-paused", display_name: "VM vm-paused", category: "virtual-machine", backend: "libvirt", unit: "vm-paused",
    enabled: true, monitored: false, status: "paused", state: "paused", can_reload: false, can_pause: true,
    last_operation: { ...webOperation(62, "failed", "domain did not resume", "resume"), service: "vm-paused" },
  });
  await page.reload();

  const resume = serviceButton(page, "vm-paused", "resume");
  await expect(resume).toHaveAttribute("aria-pressed", "true");
  await expect(resume).not.toHaveClass(/outcome-/);
  await expect(resume.locator(".outcome-badge")).toHaveCount(0);
  const colors = await resume.evaluate((el) => {
    const token = (name) => {
      const probe = document.createElement("span");
      probe.style.color = `var(${name})`;
      document.body.append(probe);
      const color = getComputedStyle(probe).color;
      probe.remove();
      return color;
    };
    return { border: getComputedStyle(el).borderTopColor, crit: token("--crit"), paused: token("--paused") };
  });
  expect(colors.border).toBe(colors.paused);
  expect(colors.border).not.toBe(colors.crit);
});

async function reloadBehindConfirmation(page) {
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard, generation: 8, daemon: { ...dashboard.daemon, hostname: "reloaded" },
  } }));
  // The real timer can refresh while a modal is open; trigger that same load
  // through the existing refresh command without interacting through the modal.
  await page.evaluate(() => document.getElementById("refresh-now").click());
  await expect(page).toHaveTitle(/Sermo - reloaded/);
}

const generationConfirmationCases = [
  { name: "service", button: '#svc-row-web [data-service-action="restart"]', dialog: "#action-confirm", confirm: "#confirm-action-btn", path: "/api/services/web/restart" },
  { name: "operator button", button: '[data-service="web"][data-service-button="flush-queue"]', dialog: "#simple-confirm", confirm: "#simple-confirm-ok", path: "/api/services/web/button/flush-queue" },
  { name: "watch", button: '#wat-row-db-replication [data-watch-action="replication-start"]', dialog: "#simple-confirm", confirm: "#simple-confirm-ok", path: "/api/watches/db-replication/replication-start" },
  { name: "notifier", section: "#notifiers-section", button: '[data-notifier-test="ops"]', dialog: "#simple-confirm", confirm: "#simple-confirm-ok", path: "/api/notifiers/ops/test" },
  { name: "SSH session", section: "#sessions-section", button: '[data-ssh-session-pid="96"]', dialog: "#simple-confirm", confirm: "#simple-confirm-ok", path: "/api/services/web/sessions/96/close" },
  { name: "watch process", open: "#wat-row-unowned-procs .row-toggle", button: '[id="exp-wat:unowned-procs"] [data-watch-process-kill]', dialog: "#simple-confirm", confirm: "#simple-confirm-ok", path: "/api/watches/unowned-procs/processes/4242/kill" },
  { name: "mount", section: "#mounts-section", button: '[data-mount="data.mount"][data-mount-action="umount"]', dialog: "#mount-umount-confirm", confirm: '[data-mount-umount-result="true"]', path: "/api/mounts/data.mount/umount" },
];

for (const scenario of generationConfirmationCases) {
  test(`${scenario.name} confirmation keeps its generation across reload`, async ({ page }) => {
    if (scenario.section && await page.locator(scenario.section).getAttribute("open") === null) {
      await page.locator(`${scenario.section} > summary`).click();
    }
    if (scenario.open) await page.locator(scenario.open).click();
    await page.locator(scenario.button).click();
    await expect(page.locator(scenario.dialog)).toBeVisible();
    await reloadBehindConfirmation(page);
    await page.route(`**${scenario.path}**`, (route) => route.fulfill({
      status: 412, json: { ok: false, message: "configuration changed; refresh and try again" },
    }));
    const request = page.waitForRequest((req) => req.method() === "POST" && new URL(req.url()).pathname === scenario.path);
    await page.locator(scenario.confirm).click();
    expect((await request).headers()["x-sermo-generation"]).toBe("7");
    await expect(page.locator("#err")).toContainText("configuration changed");
  });
}

test("action confirmation counts current cached failures between check runs", async ({ page }) => {
  const cached = { ran: false, at: new Date().toISOString(), ok: false };
  const checks = [
    { ...cached, name: "slow" },
    { ...cached, name: "stale", stale: true },
    { ...cached, name: "optional", optional: true },
    { ...cached, name: "warning", severity: "warning" },
    { ...cached, name: "sensor", reports: "state" },
    { ...cached, name: "skipped", skipped: true },
    { name: "pending", ran: false, ok: false },
    { name: "fresh", ran: true, ok: false },
  ];
  await page.route("**/api/services/web", (route) => route.fulfill({
    headers: { "X-Sermo-Generation": "7" }, json: { ...serviceDetail("web"), checks },
  }));
  await page.locator('#svc-row-web [data-service-action="restart"]').click();
  await expect(page.locator("#confirm-body")).toContainText("2 required checks failing");
  await page.keyboard.press("Escape");
});

test("confirmation preflight keeps the reviewed generation", async ({ page }) => {
  await page.locator('#svc-row-web [data-service-action="restart"]').click();
  await expect(page.locator("#action-confirm")).toBeVisible();
  await reloadBehindConfirmation(page);
  const request = page.waitForRequest((req) => req.method() === "POST" && new URL(req.url()).pathname === "/api/services/web/preflight");
  await page.locator("#confirm-preflight-btn").click();
  expect((await request).headers()["x-sermo-generation"]).toBe("7");
  await page.keyboard.press("Escape");
});

test("a confirmation closed during its preflight offers it again", async ({ page }) => {
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route("**/api/services/web/preflight", async (route) => {
    await held;
    await route.fulfill({ json: { ok: true, checks: [] } });
  });
  const preflight = page.locator("#confirm-preflight-btn");
  await page.locator('#svc-row-web [data-service-action="restart"]').click();
  await preflight.click();
  await expect(preflight).toHaveText("running…");
  await page.keyboard.press("Escape");
  await page.locator('#svc-row-db [data-service-action="restart"]').click();
  await expect(preflight).toBeEnabled();
  await expect(preflight).toHaveText("run preflight");
  release();
  await page.keyboard.press("Escape");
});

test("a failed confirmation context cannot authorize an action", async ({ page }) => {
  await page.route("**/api/services/web", (route) => route.fulfill({
    headers: { "X-Sermo-Generation": "8" }, json: serviceDetail("web"),
  }));
  await page.locator('#svc-row-web [data-service-action="restart"]').click();
  await expect(page.locator("#action-confirm")).toBeVisible();
  await expect(page.locator("#confirm-body")).toContainText("configuration changed");
  await expect(page.locator("#confirm-action-btn")).toBeDisabled();
  await page.keyboard.press("Escape");
});

test("a confirmation keeps its target when another action's context arrives late", async ({ page }) => {
  const release = {};
  for (const name of ["web", "db"]) {
    const held = new Promise((resolve) => { release[name] = resolve; });
    await page.route(`**/api/services/${name}`, async (route) => {
      await held;
      await route.fulfill({ json: serviceDetail(name) });
    });
  }
  const dialog = page.locator("#action-confirm");
  const confirm = page.locator("#confirm-action-btn");
  const late = page.waitForResponse((response) => new URL(response.url()).pathname === "/api/services/web");
  await page.locator('#svc-row-web [data-service-action="restart"]').click();
  // The dialog opens before its context, so no second action can start behind it.
  await expect(page.locator("#confirm-title")).toHaveText("RESTART web");
  await expect(dialog).toBeVisible();
  await expect(confirm).toBeDisabled();
  await page.keyboard.press("Escape");
  await expect(dialog).toBeHidden();

  await page.locator('#svc-row-db [data-service-action="stop"]').click();
  await expect(dialog).toBeVisible();
  release.web();
  await (await late).finished();
  await page.evaluate(() => new Promise((resolve) => { requestAnimationFrame(() => requestAnimationFrame(resolve)); }));
  await expect(confirm).toBeDisabled();
  release.db();
  await expect(page.locator("#confirm-body")).toContainText("db.service");
  await expect(page.locator("#confirm-title")).toHaveText("STOP db");
  const request = page.waitForRequest((req) => req.method() === "POST");
  await confirm.click();
  expect(new URL((await request).url()).pathname).toBe("/api/services/db/stop");
});

for (const action of ["umount", "alert"]) {
  test(`a late mount ${action} answer does not take over an open confirmation`, async ({ page }) => {
    let release;
    const held = new Promise((resolve) => { release = resolve; });
    const blockers = [{ pid: 4242, user: "ops", exe: "/usr/bin/tail" }];
    await page.route("**/api/mounts/*/blockers**", async (route) => {
      const slow = route.request().url().includes("data.mount");
      if (slow) await held;
      await route.fulfill({ json: { can_umount: true, can_alert: true, blockers } });
    });
    if (await page.locator("#mounts-section").getAttribute("open") === null) {
      await page.locator("#mounts-section > summary").click();
    }
    const dialog = action === "umount" ? "#mount-umount-confirm" : "#simple-confirm";
    const late = page.waitForResponse((response) => response.url().includes("/api/mounts/data.mount/blockers"));
    await page.locator(`[data-mount="data.mount"][data-mount-action="${action}"]`).click();
    await page.locator(`[data-mount="backup.mount"][data-mount-action="${action}"]`).click();
    await expect(page.locator(dialog)).toContainText("backup.mount");
    release();
    await (await late).finished();
    await page.evaluate(() => new Promise((resolve) => { requestAnimationFrame(() => requestAnimationFrame(resolve)); }));
    await expect(page.locator(dialog)).toContainText("backup.mount");
    await expect(page.locator(dialog)).not.toContainText("data.mount");
    await expect(page.locator("#err")).toContainText(`${action} data.mount`);
    const request = page.waitForRequest((req) => req.method() === "POST");
    await page.locator(`${dialog} .danger-btn, ${dialog} #simple-confirm-ok`).click();
    expect(new URL((await request).url()).pathname).toBe(`/api/mounts/backup.mount/${action}`);
  });
}

test("service SLA renders a status-page bar strip with incidents", async ({ page }) => {
  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator('[data-service-detail="web"]');
  const strip = detail.locator(".sla-chart-panel .sla-bars");
  await expect(strip).toBeVisible();
  await expect(strip.locator(".sla-bar-seg")).toHaveCount(90);
  await expect(strip.locator(".sla-bar-seg:not(.sla-gap)")).toHaveCount(2);
  await expect(detail.locator(".sla-bars-axis")).toContainText("now");
  await expect(detail.locator(".sla-incident-list")).toContainText("Incidents");
});

test("an availability with a failure in it never reads 100%", async ({ page }) => {
  await page.route("**/api/services/web/sla**", (route) => route.fulfill({ json: { points: [
    { start: new Date(Date.now() - 5 * 60 * 1000).toISOString(), up: 99999, total: 100000, down_buckets: 1 },
  ] } }));
  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator('[data-service-detail="web"]');
  const panel = detail.locator(".sla-chart-panel");
  await expect(detail).toContainText("1 affected minute · 99.99%");
  await expect(panel.locator(".sla-bar-seg:not(.sla-gap)").first()).toHaveAttribute("title", /99\.99% · 99999\/100000 · 0\.01% down, 1 minute affected$/);
  await expect(detail.locator(".sla-check-strip .sla-pct").first()).toHaveText("99.99%");
});

// A check's availability comes from the same endpoint and window as the service
// timeline, and renders the same band. The band is what keeps unobserved time
// visible: the previous per-check strip collapsed a barely-measured window into
// a flat 100% bar, which read as a fully measured window.
test("check SLA uses the service series endpoint and hatches unobserved time", async ({ page }) => {
  const checkRequest = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname === "/api/services/web/sla" && url.searchParams.get("check") === "latency";
  });
  await page.locator("#svc-row-web .row-toggle").click();
  await checkRequest;

  const cell = page.locator('[data-service-detail="web"] .sla-check-strip').first();
  const bars = cell.locator(".sla-bar-seg");
  await expect(bars).toHaveCount(90);
  const serviceBand = page.locator('[data-service-detail="web"] .sla-chart-panel .sla-bars');
  await expect(serviceBand).toBeVisible();
  const checkBandHeight = await cell.locator(".sla-bars").evaluate((band) => getComputedStyle(band).height);
  const serviceBandHeight = await serviceBand.evaluate((band) => getComputedStyle(band).height);
  const checkCellMinWidth = await cell.evaluate((strip) => getComputedStyle(strip.parentElement).minWidth);
  const expectedCheckCellMinWidth = await cell.evaluate((strip) => {
    const rem = parseFloat(getComputedStyle(document.documentElement).fontSize);
    return Math.min(24 * rem, strip.ownerDocument.defaultView.innerWidth * 0.30);
  });
  expect(parseFloat(checkBandHeight)).toBeCloseTo(parseFloat(serviceBandHeight), 1);
  expect(parseFloat(checkCellMinWidth)).toBeCloseTo(expectedCheckCellMinWidth, 1);
  // The mock's single check sample sits 10 minutes into a 24h window, so every
  // bar before it must stay hatched rather than inherit the window's ratio.
  expect(await cell.locator(".sla-bar-seg.sla-gap").count()).toBeGreaterThan(0);
  await expect(cell.locator(".sla-count")).toHaveText("40/40");
});

// A host-wide count says how many; only the per-service breakdown says who. The
// figures come from the service list the dashboard already holds, so the section
// costs no request, and each name opens that service rather than just printing it.
// A watch sub-table names the column after the number it shows: fds reads
// "Allocated" with the live count, never a generic "Value" header pointing at
// whatever reading happened to come first.
test("the fds watch table names its column Allocated", async ({ page }) => {
  const row = page.locator("#wat-row-host-fds");
  await expect(row).toContainText("879072");
  const fdsHeader = page.locator('th[data-watch-type-sort-type="fds"][data-watch-type-sort="allocated"]');
  await expect(fdsHeader.first()).toBeVisible();
  await expect(fdsHeader.first()).toHaveText("Allocated");
  await expect(page.locator('th[data-watch-type-sort-type="fds"][data-watch-type-sort="value"]')).toHaveCount(0);
});

test("the net, fds and nfs tables show and sort their own reading", async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== "desktop", "wide desktop layout only");
  await page.setViewportSize({ width: 1600, height: 900 });
  const watch = (name, checkType, extra) => ({ name, check_type: checkType, enabled: true, monitored: true, state: "ok", ...extra });
  const net = (name, link, state) => watch(name, "net", { state, readings: [{ field: "state", label: "State", value: link }] });
  await page.route("**/api/watches", (route) => route.fulfill({ json: [
    net("eth0", "up", "failed"), net("eth1", "down", "ok"),
    // With a ceiling the count is on the meter, not in the readings.
    watch("handles", "fds", { meter: { kind: "fds", count: 12000, max: 3200000, used_pct: 0.375 } }),
    watch("export", "nfs", { readings: [{ field: "latency_ms", label: "Latency", value: "3 ms", number: 3 }] }),
  ] }));
  await refreshDashboard(page);
  await expect(page.locator('#wat-row-handles [data-watch-type-column="allocated"]')).toHaveText("12,000");
  await expect(page.locator('#wat-row-export [data-watch-type-column="latency_ms"]')).toHaveText("3 ms");

  const link = page.locator("th[data-watch-type-sort-type=net]", { hasText: "Link" });
  await link.click();
  await expect(link).toHaveAttribute("aria-sort", "ascending");
  await expect(page.locator("th[data-watch-type-sort-type=net]", { hasText: "State" })).toHaveAttribute("aria-sort", "none");
  const order = () => page.locator('tr[id^="wat-row-eth"]').evaluateAll((rows) => rows.map((row) => row.id));
  await expect.poll(order).toEqual(["wat-row-eth1", "wat-row-eth0"]);
});

// A byte column sorts by the reading's number, not its text: sorted as text,
// "1.2 GiB" would read as 1.2 and land below "900 B". Below 1420px the typed
// table hides its middle columns, so the header is clicked on a wide desktop.
test("the replication table sorts pending binlog by size, not by its text", async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== "desktop", "wide desktop layout only");
  await page.setViewportSize({ width: 1600, height: 900 });
  const header = page.locator('th[data-watch-type-sort-type="replication"][data-watch-type-sort="pending_bytes"]').first();
  await expect(header).toHaveText("Pending");
  const table = page.locator("table.watch-type-table").filter({ has: header });
  const order = () => table.locator('tbody > tr[id^="wat-row-"]').evaluateAll((rows) => rows.map((row) => row.id));
  await header.click();
  await expect.poll(order).toEqual(["wat-row-db-replication-eu", "wat-row-db-replication"]);
  await header.click();
  await expect.poll(order).toEqual(["wat-row-db-replication", "wat-row-db-replication-eu"]);
});

test("the file table sorts ages by their length in every unit", async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== "desktop", "wide desktop layout only");
  await page.setViewportSize({ width: 1600, height: 900 });
  // Each age as the daemon spells it: the head unit grows with the length.
  const ages = { minutes: "50m", hours: "70h 15m", days: "5d 3h", months: "8mo 1d", years: "2y 4mo" };
  await page.route("**/api/watches", (route) => route.fulfill({ json: Object.entries(ages).reverse().map(([name, value]) => ({
    name, check_type: "file", enabled: true, monitored: true, state: "ok", readings: [{ field: "age", label: "Age", value }],
  })) }));
  await page.locator("#refresh-now").click();
  await expect(page.locator("#wat-row-years")).toBeVisible();
  await page.locator('th[data-watch-type-sort-type="file"][data-watch-type-sort="age"]').click();
  const order = () => page.locator('table.watch-type-table tbody > tr[id^="wat-row-"]').evaluateAll((rows) => rows.map((row) => row.id.slice("wat-row-".length)));
  await expect.poll(order).toEqual(Object.keys(ages));
});

test("diagnostic watch columns keep freshness, network identity, and SMART interface visible", async ({ page }) => {
  const geoip = page.locator("#wat-row-geoip-database-freshness");
  const network = page.locator("#wat-row-net-wan");
  const smart = page.locator("#wat-row-smart-sdb");

  await expect(page.locator('th[data-watch-type-sort-type="file-summary"][data-watch-type-sort="age"]')).toHaveText("Age");
  await expect(geoip).toContainText("8mo 1d");
  await expect(page.locator('th[data-watch-type-sort-type="net"][data-watch-type-sort="driver"]')).toHaveText("Driver");
  await expect(page.locator('th[data-watch-type-sort-type="net"][data-watch-type-sort="speed"]')).toHaveText("Speed");
  await expect(page.locator('th[data-watch-type-sort-type="net"][data-watch-type-sort="addresses"]')).toHaveText("IP");
  await expect(network).toContainText("ice");
  await expect(network).toContainText("25000 Mbps");
  await expect(network).toContainText("192.0.2.10, 2001:db8::10");
  await expect(page.locator('th[data-watch-type-sort-type="smart"][data-watch-type-sort="bus"]')).toHaveText("Interface");
  await expect(smart).toContainText("nvme");

  if ((page.viewportSize() || {}).width > 1024) {
    await expect(geoip.locator('[data-watch-type-column="age"]')).toBeVisible();
    await expect(network.locator('[data-watch-type-column="driver"]')).toBeVisible();
    await expect(network.locator('[data-watch-type-column="speed"]')).toBeVisible();
    await expect(network.locator('[data-watch-type-column="addresses"]')).toBeVisible();
    await expect(smart.locator('[data-watch-type-column="bus"]')).toBeVisible();
  }
});

test("an fds watch names the services holding the descriptors", async ({ page }) => {
  await page.locator("#wat-row-host-fds .row-toggle").click();
  const held = page.locator('[id="exp-wat:host-fds"] .count-holder');
  await expect(held.first()).toContainText("web");
  // web holds 4096 of the 4608 attributed to services.
  await expect(held.first()).toContainText("88.89%");
  await expect(page.locator('[id="exp-wat:host-fds"]')).toContainText("Held by");

  await held.first().locator("button").click();
  await expect(page.locator('[data-service-detail="web"]')).toBeVisible();
});

// The page never scrolls sideways: not on a phone, not on a tablet, not on a
// laptop, and not while a row carries a warning reason, a long unbroken
// diagnostic or an expanded detail. A wide cell wraps instead of widening the
// table — the alternative is the whole dashboard deforming exactly when a
// service fails, which is when it is being read.
test("no viewport lets the page scroll sideways", async ({ page }) => {
  for (const [width, height] of [[1440, 900], [1366, 768], [834, 1112], [412, 915]]) {
    await page.setViewportSize({ width, height });
    await page.locator("#svc-row-web .row-toggle").click();
    await expect(page.locator('[data-service-detail="web"]')).toBeVisible();
    await page.locator("#wat-row-net-wan .row-toggle").click();
    await expect(page.locator('[id="exp-wat:net-wan"]')).toBeVisible();
    const overflow = await page.evaluate(() => {
      const doc = document.documentElement;
      return doc.scrollWidth - doc.clientWidth;
    });
    expect(overflow, `${width}x${height} overflows by ${overflow}px`).toBe(0);
    // close them again so the next width re-measures a fresh expansion
    await page.locator("#svc-row-web .row-toggle").click();
    await page.locator("#wat-row-net-wan .row-toggle").click();
  }
});

// The events feed opens on the last 24 hours, and an explicitly healthy state
// reading renders green — "none degraded" answers at a glance where a 0 only
// encodes it.
test("events default to the last day and state readings colour by health", async ({ page }) => {
  await expect(page.locator("#event-range")).toHaveValue("24h");
  await page.locator("#wat-row-raid-md9 .row-toggle").click();
  const exp = page.locator('[id="exp-wat:raid-md9"]');
  await expect(exp.locator(".watch-reading-value.good")).toHaveText("none");
  await expect(exp.locator(".watch-reading-value.inactive")).toHaveText("recovering");
});

// An available source with nobody connected has nothing to say and nothing to
// close, so it renders no row at all. Its ssh sessions live under a different
// source key, so the web ssh session surviving proves the filter matched the
// empty db source, not the kind. The tmux empty-server row (a real process an
// admin can kill) is covered separately.
test("an available ssh source with no sessions renders no row", async ({ page }) => {
  await expect(page.locator("#session-rows tr", { hasText: "pts/11" })).toHaveCount(1);
  const empty = page.locator("#session-rows tr", { hasText: "No active sessions" });
  await expect(empty).toHaveCount(1);
  await expect(empty).toContainText("tmux");
});

// A configured operator button renders with its label, confirms, and posts to
// its own route; the command never reaches the browser.
test("a service operator button confirms and posts its route", async ({ page }) => {
  let buttonURL = null;
  await page.route("**/api/services/web/button/flush-queue", async (route) => {
    buttonURL = new URL(route.request().url());
    await route.fulfill({ json: { ok: true, message: "Flush queue: ok" } });
  });
  // The operator commands sit in a row of their own under the service's.
  const commands = page.locator("#svc-row-web + .svc-commands-row");
  await commands.getByRole("button", { name: /Flush queue/ }).click();
  await expect(page.locator("#simple-confirm-message")).toContainText("Flush queue");
  const refreshed = page.waitForRequest((request) => new URL(request.url()).pathname === "/api/dashboard", { timeout: 5000 });
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => buttonURL && buttonURL.pathname).toBe("/api/services/web/button/flush-queue");
  // The command may have changed the service: the page reads it back at once.
  await refreshed;
});

// The manual replication start is the DBA's repair executed by Sermo: the
// button explains what runs, confirms, and posts the replication-start action.
test("a replication watch offers its manual start behind confirmation", async ({ page }) => {
  let startURL = null;
  await page.route("**/api/watches/db-replication/replication-start", async (route) => {
    startURL = new URL(route.request().url());
    await route.fulfill({ json: { ok: true, message: "replication started" } });
  });
  const row = page.locator("#wat-row-db-replication");
  await expect(row).toContainText("192.0.2.30");
  await row.getByRole("button", { name: /Start replication/ }).click();
  await expect(page.locator("#simple-confirm-message")).toContainText("START REPLICA");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => startURL && startURL.pathname).toBe("/api/watches/db-replication/replication-start");
});

// expand_control lets the admin choose the size: the dialog asks for it, an
// empty field keeps then.expand.by, and a watch without the block confirms its
// configured size with no field at all.
test("watch expand asks for a size only when expand_control allows one", async ({ page }) => {
  const gib = 1024 ** 3;
  await page.route("**/api/watches", (route) => route.fulfill({ json: [
    { name: "storage-data", check_type: "storage", category: "storage", enabled: true, monitored: true, state: "ok",
      storage: { path: "/data" }, expand: { by_bytes: 5 * gib, max_bytes: 50 * gib } },
    { name: "storage-backup", check_type: "storage", category: "storage", enabled: true, monitored: true, state: "ok",
      storage: { path: "/backup" }, expand: { by_bytes: 5 * gib } },
  ] }));
  await page.reload();
  const posts = [];
  await page.route("**/api/watches/*/expand**", (route) => {
    const url = new URL(route.request().url());
    posts.push(url.pathname + url.search);
    return route.fulfill({ json: { ok: true, message: "expanded" } });
  });
  const dialog = page.locator("#simple-confirm");
  const size = page.locator("#simple-confirm-input");

  const chosen = page.locator('#wat-row-storage-data [data-watch-action="expand"]');
  await expect(chosen).toHaveText("expand…");
  await chosen.click();
  await expect(dialog).toBeVisible();
  await expect(size).toBeFocused();
  await expect(size).toHaveAccessibleName(/Grow by, up to 50/);
  await expect(size).toHaveAttribute("placeholder", /5.*if empty/);
  const accessibility = await new AxeBuilder({ page }).include("#simple-confirm").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze();
  expect(accessibility.violations).toEqual([]);
  await size.fill(" 20G ");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => posts).toEqual(["/api/watches/storage-data/expand?by=20G"]);

  await chosen.click();
  await expect(size).toHaveValue("");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => posts.length).toBe(2);
  expect(posts[1]).toBe("/api/watches/storage-data/expand");

  // Cancelling sends nothing, whatever the field holds.
  await chosen.click();
  await size.fill("30G");
  await dialog.getByRole("button", { name: "Cancel confirmation" }).click();
  await expect(dialog).toBeHidden();

  const configured = page.locator('#wat-row-storage-backup [data-watch-action="expand"]');
  await expect(configured).toHaveText(/expand 5/);
  await configured.click();
  await expect(page.locator("#simple-confirm-input-wrap")).toBeHidden();
  await expect(page.locator("#simple-confirm-message")).toContainText("/backup");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => posts.length).toBe(3);
  expect(posts[2]).toBe("/api/watches/storage-backup/expand");
});

// A boolean state renders as an SLA-style band, never a line chart: a line
// through 0/1 draws slopes that never happened. The band reuses the service SLA
// panel wholesale, a warning-severity band caps its failing colour at amber, and
// a file watch — which keeps no availability at all — still gets its size band.
test("state metrics render as bands, amber for warnings", async ({ page }) => {
  const degradedSeries = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname === "/api/watches/raid-md9/sla" && url.searchParams.get("metric") === "degraded";
  });
  await page.locator("#wat-row-raid-md9 .row-toggle").click();
  await degradedSeries;
  const exp = page.locator('[id="exp-wat:raid-md9"]');
  const degraded = exp.locator('[data-band-metric="degraded"]');
  await expect(degraded).toContainText("Degraded arrays");
  await expect(degraded.locator(".sla-bars .sla-bar-seg").first()).toBeVisible();
  // no line chart for a band metric, and no metric row addressed by the line id
  await expect(exp.locator('[data-watch-metric="degraded"]')).toHaveCount(0);
  await expect(degraded.locator("svg")).toHaveCount(0);

  // recovering: the failing bucket wears amber, never the red-scale classes
  const recovering = exp.locator('[data-band-metric="recovering"]');
  await expect(recovering.locator(".sla-bar-seg.sla-down-low").first()).toBeVisible();
  await expect(recovering.locator(".sla-bar-seg.sla-down-mid, .sla-bar-seg.sla-down-high, .sla-bar-seg.sla-down-full")).toHaveCount(0);

  // the file watch has no Availability section, yet its size band renders
  await page.locator("#wat-row-dead-letter .row-toggle").click();
  const dead = page.locator('[id="exp-wat:dead-letter"]');
  await expect(dead.locator('[data-band-metric="size"] .sla-bars')).toBeVisible();
  await expect(dead.getByRole("heading", { name: "Availability" })).toHaveCount(0);
});

// A host watch that publishes a numeric reading graphs it with the panel a
// service check's metric gets — same markup, same window selector, same chart.
// Only the request differs: a watch has one check, so ?metric= alone names the
// series. Its Graphs window is separate from its Availability one, because the
// two read different series.
test("a watch graphs its numeric reading with the service metric panel", async ({ page }) => {
  const series = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname === "/api/watches/net-wan/metrics" && url.searchParams.get("metric") === "used_pct";
  });
  await page.locator("#wat-row-net-wan .row-toggle").click();
  await series;

  const panel = page.locator('[id="exp-wat:net-wan"] [data-watch-metric="used_pct"]');
  await expect(panel).toContainText("used pct");
  await expect(panel).toContainText("avg 12%");
  await expect(panel.locator("svg")).toBeVisible();

  const weekly = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname === "/api/watches/net-wan/metrics" && url.searchParams.get("since") === "168h";
  });
  await page.locator('[id="exp-wat:net-wan"] [data-window-kind="setWatchMetricWin"][data-window-value="168h"]').click();
  await weekly;
  // Moving the graphs window must not drag the availability panel with it.
  await expect(page.locator('[id="exp-wat:net-wan"] [data-window-kind="setSLAWin"][data-window-value="168h"]'))
    .toHaveAttribute("aria-pressed", "false");
});

// A clock offset is signed and small: the chart has to keep both the sign and
// the millisecond.
test("a metric below zero is drawn inside its chart", async ({ page }) => {
  const now = Date.now();
  const point = (minutes, value) => ({ start: new Date(now - minutes * 60 * 1000).toISOString(), n: 1, avg: value, min: value, max: value });
  await page.route("**/api/watches/net-wan/metrics**", (route) => route.fulfill({ json: {
    unit: "s", summary: { count: 2, avg: -0.003, min: -0.004, max: -0.002 }, points: [point(600, -0.004), point(5, -0.002)],
  } }));
  await page.locator("#wat-row-net-wan .row-toggle").click();
  const panel = page.locator('[id="exp-wat:net-wan"] [data-watch-metric="used_pct"]');
  await expect(panel).toContainText("avg -0.003 s · min -0.004 s · max -0.002 s");
  const chart = panel.locator("svg");
  await expect(chart).toHaveAttribute("aria-label", /latest -0\.002 s, peak -0\.002 s$/);
  const [heights, height] = await chart.evaluate((svg) => [
    svg.querySelector("polyline").getAttribute("points").split(" ").map((pair) => Number(pair.split(",")[1])),
    svg.viewBox.baseVal.height,
  ]);
  expect(Math.max(...heights)).toBeLessThan(height);
  expect(heights[0]).toBeGreaterThan(heights[1]);

  // The chart shrinks to a phone's width and its labels with it.
  await page.setViewportSize({ width: 412, height: 915 });
  const label = await chart.locator("text").first().evaluate((text) => {
    const svg = text.ownerSVGElement;
    const muted = document.createElement("span");
    muted.style.color = "var(--text-2)";
    document.body.append(muted);
    const token = getComputedStyle(muted).color;
    muted.remove();
    const style = getComputedStyle(text);
    return { muted: style.fill === token, size: Number.parseFloat(style.fontSize) * svg.getBoundingClientRect().width / svg.viewBox.baseVal.width };
  });
  expect(label.muted).toBe(true);
  expect(label.size).toBeGreaterThanOrEqual(9);
});

// An application and a host watch draw availability with the service's own
// panel: the same band, the same 1h..1y selector, the same request protocol.
// Only the series differs — an application reads the service it maps to, a watch
// reads its own — which is what a separate, hand-rolled band used to obscure.
test("application and watch availability reuse the service SLA panel", async ({ page }) => {
  const appSeries = page.waitForRequest((request) => new URL(request.url()).pathname === "/api/services/nginx/sla");
  await page.locator("#app-row-nginx .row-toggle").click();
  await appSeries;
  const appPanel = page.locator('[id="exp-app:nginx"]');
  await expect(appPanel.locator("h2")).toContainText("Availability");
  await expect(appPanel.locator(".sla-chart-panel .sla-bar-seg")).toHaveCount(90);
  await expect(appPanel.locator('[data-window-kind="setSLAWin"]')).toHaveCount(5);

  // The selector refetches on the window it names, exactly as a service's does.
  const weekSeries = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname === "/api/services/nginx/sla" && url.searchParams.get("since") === "168h";
  });
  await appPanel.locator('[data-window-kind="setSLAWin"][data-window-value="168h"]').click();
  await weekSeries;

  const watchSeries = page.waitForRequest((request) => new URL(request.url()).pathname === "/api/watches/net-wan/sla");
  await page.locator("#wat-row-net-wan .row-toggle").click();
  await watchSeries;
  await expect(page.locator('[id="exp-wat:net-wan"] .sla-chart-panel .sla-bar-seg')).toHaveCount(90);

  // An application behind no monitored service has no availability to show.
  await page.locator("#app-row-postgres .row-toggle").click();
  await expect(page.locator('[id="exp-app:postgres"] .sla-chart-panel')).toHaveCount(0);
});

test("service detail graphs named check metrics and reports fetch failures", async ({ page }) => {
  const namedMetricRequest = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname === "/api/services/web/metrics"
      && url.searchParams.get("check") === "users"
      && url.searchParams.get("metric") === "count";
  });
  await page.locator("#svc-row-web .row-toggle").click();
  await namedMetricRequest;
  const webMetric = page.locator('[data-service-metric-check="users"][data-service-metric-name="count"]').first();
  await expect(webMetric).toContainText("users · count");
  await expect(webMetric).toContainText("avg 2 users");
  await expect(webMetric.locator("svg")).toBeVisible();

  const failedMetricRequest = page.waitForRequest((request) => {
    const url = new URL(request.url());
    return url.pathname === "/api/services/db/metrics"
      && url.searchParams.get("check") === "users"
      && url.searchParams.get("metric") === "count";
  });
  await page.locator("#svc-row-db .row-toggle").click();
  await failedMetricRequest;
  const dbMetric = page.locator('[data-service-detail="db"] [data-service-metric-check="users"][data-service-metric-name="count"]');
  await expect(dbMetric).toContainText("Failed to load users · count: HTTP 500");
});

test("the process table reports each process's busiest core beside its total", async ({ page }) => {
  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator('[data-service-detail="web"]');
  const table = detail.getByRole("table", { name: "Service processes" });

  // Max core sits immediately after CPU: the two answer different questions, and a
  // process spread over eight cores reports the same total as one pegging a single
  // core. Process CPU is already single-core normalized, so each gets one column,
  // not a percentage column plus an identical bar column.
  const headers = table.locator("thead th");
  await expect(headers).toHaveCount(10);
  await expect(headers.nth(4)).toHaveText("CPU");
  await expect(headers.nth(5)).toHaveText("Max core");

  // 96.25% total, busiest thread 61.5% of one core: the row must show both, so the
  // busiest-thread figure can never be read as the process total.
  const cells = table.locator("tbody tr").first().locator("td");
  await expect(cells.nth(4)).toContainText("96.25%");
  await expect(cells.nth(5)).toContainText("61.5%");
  // Measured, not bounded: the distinction lives in the tooltip, since a marker on the
  // cell would sit on every row of an idle host and so distinguish nothing.
  await expect(cells.nth(5).locator("[title]").first())
    .toHaveAttribute("title", /busiest thread/);

  // The aggregate no longer restates it in the General data grid: it would hide
  // which process the peak belongs to.
  await expect(detail.locator(".runtime-grid")).not.toContainText("core peak");
});

test("sudo residual sessions keep an enabled close and unsafe issues a disabled close", async ({ page }) => {
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard,
    sessions: {
      sources: [{ kind: "ssh", service: "web", state: "partial", issues: [{
        user: "unknown", terminal: "pts/99", can_close: false, message: "No trusted process identity",
      }] }],
      ssh: [{ service: "web", user: "apache", terminal: "pts/42", pid: 301, start_ticks: 100, residual: true, can_close: true }],
      terminal: [],
    },
  } }));
  await page.reload();
  const residual = page.locator("#session-rows tr", { hasText: "pts/42" });
  await expect(residual).toContainText("residual");
  await expect(residual).toContainText("sudo terminal retained after SSH disconnected");
  await expect(residual.getByRole("button", { name: "Close SSH session pts/42 of apache" })).toBeEnabled();
  const unsafe = page.locator("#session-rows tr", { hasText: "pts/99" });
  await expect(unsafe.getByRole("button", { name: "Close SSH session pts/99 of unknown" })).toBeVisible();
  await expect(unsafe.getByRole("button", { name: "Close SSH session pts/99 of unknown" })).toBeDisabled();
});

test("sessions panel shows metrics, sorts columns and closes verified SSH and tmux", async ({ page }) => {
  let closeRequest = null;
  let managedCloseRequest = null;
  let tmuxCloseRequest = null;
  await page.route("**/api/services/web/sessions/96/close**", async (route) => {
    closeRequest = new URL(route.request().url());
    await route.fulfill({ json: { ok: true, message: "close SSH session ok" } });
  });
  await page.route("**/api/services/web/sessions/95/close**", async (route) => {
    managedCloseRequest = new URL(route.request().url());
    await route.fulfill({ json: { ok: true, message: "close managed SSH session ok" } });
  });
  await page.route("**/api/services/web/terminal-sessions/tmux-root/close**", async (route) => {
    tmuxCloseRequest = new URL(route.request().url());
    await route.fulfill({ json: { ok: true, message: "close terminal session ok" } });
  });

  const sessions = page.getByRole("table", { name: "Current SSH, tmux, screen and SMB sessions" });
  await expect(sessions).toContainText("root");
  await expect(sessions).toContainText("pts/11");
  await expect(sessions).toContainText("pts/0");
  await expect(sessions).toContainText("executable /usr/lib/sshd-session was replaced");
  const unavailableRow = sessions.locator("tr", { hasText: "pts/0" });
  const verifiedRow = sessions.locator("tr", { hasText: "pts/11" });
  await expect(unavailableRow.locator("td").nth(3)).toHaveText("95");
  await expect(unavailableRow.locator('[data-ssh-session-close]')).toHaveCount(1);
  await expect(verifiedRow.locator("td").nth(2)).not.toContainText("PID 96");
  await expect(verifiedRow.locator("td").nth(3)).toHaveText("96");
  await expect(sessions).toContainText("120s");
  await expect(sessions).toContainText("1 MiB");
  await expect(sessions).toContainText("1 KB/s / 250 B/s");
  await expect(sessions).toContainText("ops");
  await expect(sessions).not.toContainText("screen-root");
  await expect(sessions).toContainText("No active sessions");

  await verifiedRow.locator('[data-ssh-session-close]').click();
  await expect(page.locator("#simple-confirm")).toBeVisible();
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => closeRequest && closeRequest.searchParams.get("terminal")).toBe("pts/11");
  expect(closeRequest.searchParams.get("start_ticks")).toBe("1234");
  expect(closeRequest.searchParams.has("managed_by_logind")).toBe(false);

  await unavailableRow.locator('[data-ssh-session-close]').click();
  await expect(page.locator("#simple-confirm-message")).toContainText("systemd-logind");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => managedCloseRequest && managedCloseRequest.searchParams.get("managed_by_logind")).toBe("true");
  expect(managedCloseRequest.searchParams.get("terminal")).toBe("pts/0");
  expect(managedCloseRequest.searchParams.get("start_ticks")).toBe("1200");

  await page.locator('#session-filters [data-filter="tmux"]').click();
  await sessions.getByRole("columnheader", { name: /Idle/ }).click();
  await expect(sessions.locator("tbody tr").first()).toContainText("build");
  await sessions.locator('[data-terminal-session="ops"]').click();
  await expect(page.locator("#simple-confirm")).toBeVisible();
  await expect(page.locator("#simple-confirm-message")).toContainText("all its windows, panes and running programs");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => tmuxCloseRequest && tmuxCloseRequest.searchParams.get("session")).toBe("ops");
  expect(tmuxCloseRequest.searchParams.get("identity")).toBe("$7:90");
});

// Database statements have their own summary and SQL expansion.
test("database statements render in their own table, longest first", async ({ page }) => {
  const queries = page.getByRole("table", { name: "Running database statements" });
  await expect(queries).toBeVisible();
  const rows = queries.locator(".db-query-row");
  await expect(rows).toHaveCount(3);
  await expect(rows.first()).toContainText("tac_prod");
  await expect(rows.first()).toHaveClass(/row-warning/);
  await expect(queries).not.toContainText("SELECT");
  await expect(rows.nth(2)).not.toHaveClass(/row-warning/);
  // SQL occupies a separate full-width row, including its truncation notice.
  await rows.first().locator("[data-db-query-expand]").click();
  const long = queries.locator(".db-query-expansion");
  await expect(long).toContainText("GROUP BY ga.geoare_id…");
  await expect(long).toContainText("truncated by the daemon");
  await expect(long).toContainText("Connection ID");
  await expect(long).toContainText("OS TID");
  await expect(long).toContainText("4102");
  await expect(long).toContainText("279932773");
  await expect(long).toContainText("localhost:45732");
  await expect(long).toContainText("Sample");
  await expect(long.locator("td")).toHaveAttribute("colspan", "11");
  // A host watch's statement has no service to act through.
  await expect(rows.nth(1)).toContainText("unavailable");
  await expect(rows.nth(1).locator("[data-db-query-kill]")).toHaveCount(0);
  await expect(page.locator('#session-filters [data-filter="database"]')).toContainText("database 3");
});

test("the database filter and search narrow the statements", async ({ page }) => {
  const sessions = page.getByRole("table", { name: "Current SSH, tmux, screen and SMB sessions" });
  const queries = page.getByRole("table", { name: "Running database statements" });
  await page.locator('#session-filters [data-filter="database"]').click();
  await expect(sessions).toBeHidden();
  await expect(queries.locator("tbody tr")).toHaveCount(3);
  await page.locator("#session-search").fill("analytics");
  await expect(queries.locator("tbody tr")).toHaveCount(1);
  await expect(queries).toContainText("reporting");
  await page.locator("#session-search").fill("geo_areas");
  await expect(queries.locator("tbody tr")).toHaveCount(1);
  await expect(queries).toContainText("tac_prod");
  await page.locator("#session-search").fill("");
  await page.locator('#session-filters [data-filter="ssh"]').click();
  await expect(queries).toBeHidden();
  await expect(sessions).toBeVisible();
});

test("database rows toggle from any summary cell and keep detail and action clicks independent", async ({ page }) => {
  const table = page.locator(".db-queries-table");
  const row = table.locator(".db-query-row").first();
  const toggle = row.locator("[data-db-query-expand]");
  const running = row.locator("td").nth(5);
  await running.click();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await table.locator(".db-query-text").click();
  await table.locator(".db-query-detail .runtime-grid > div").filter({ hasText: /^Client/ }).click();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await row.locator("[data-db-query-kill]").click();
  await expect(page.locator("#simple-confirm")).toBeVisible();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await page.locator('#simple-confirm [data-simple-result="false"]').click();
  // Empty space beside an action button also belongs to the row.
  await row.locator("td").last().click({ position: { x: 2, y: 2 } });
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  await toggle.focus();
  await page.keyboard.press("Space");
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await running.click();
  await expect(table.locator(".db-query-expansion")).toHaveCount(0);
});

test("database details show each summary field only when its column is hidden, including after resizing", async ({ page }) => {
  const inventory = structuredClone(dashboard.sessions);
  inventory.database[0].user = "reporting_application_user_with_a_long_name";
  inventory.database[0].database = "production_analytics_database_with_a_long_name";
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, sessions: inventory } }));
  await page.reload();
  const table = page.locator(".db-queries-table");
  const row = table.locator(".db-query-row").first();
  await row.locator("[data-db-query-expand]").click();
  const detail = table.locator(".db-query-detail");
  const field = label => detail.locator(".runtime-grid > div").filter({ has: page.locator("span.muted", { hasText: new RegExp(`^${label}$`) }) });
  const columns = [
    ["type", ["Engine"]], ["database", ["Database"]], ["id", ["Connection ID"]],
    ["state", ["Command", "State"]], ["cpu-thread", ["CPU thread"]], ["cpu", ["CPU total"]], ["memory", ["Memory"]], ["io", ["IO R/W"]],
  ];
  for (const width of [1440, 1420, 641, 640, 390, 1440]) {
    await page.setViewportSize({ width, height: 1000 });
    await expect(detail).toBeVisible();
    for (const [column, labels] of columns) {
      const visible = await row.locator(`.db-col-${column}`).isVisible();
      for (const label of labels) {
        await expect(field(label), `${label} at ${width}px`).toBeVisible({ visible: !visible });
      }
    }
    for (const label of ["Service", "Check", "Client", "OS TID", "Query ID", "Sample"]) {
      await expect(field(label)).toBeVisible();
    }
    await expect(field("User")).toHaveCount(0);
    await expect(field("Running")).toHaveCount(0);
    await expect(detail.locator("code")).toContainText("SELECT ga.geoare_id");
    expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBeLessThanOrEqual(1);
  }
});

test("database expansions follow exact statements through refresh, sorting and filtering", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 });
  const inventory = structuredClone(dashboard.sessions);
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, sessions: inventory } }));
  await page.reload();
  const table = page.locator(".db-queries-table");
  const row = table.locator(".db-query-row", { hasText: "36762377" });
  const toggle = row.locator("[data-db-query-expand]");
  await toggle.focus();
  await page.keyboard.press("Enter");
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  const expansion = table.locator(".db-query-expansion");
  await expect(expansion).toContainText("SELECT ga.geoare_id");
  const controlledID = await toggle.getAttribute("aria-controls");
  expect(await expansion.getAttribute("id")).toBe(controlledID);

  await table.locator('th[data-sort="id"]').click();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await page.locator("#session-search").fill("analytics");
  await expect(expansion).toHaveCount(0);
  await page.locator("#session-search").fill("");
  await expect(expansion).toContainText("SELECT ga.geoare_id");
  inventory.database[0].elapsed_seconds += 30;
  await page.locator("#refresh-now").click();
  await expect(expansion).toHaveAttribute("id", controlledID);

  // A new statement on the same connection must start collapsed.
  inventory.database[0].identity = "36762377:replacement";
  inventory.database[0].query = "SELECT 'replacement'";
  await page.locator("#refresh-now").click();
  await expect(expansion).toHaveCount(0);
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
  await toggle.click();
  await expect(expansion).toContainText("SELECT 'replacement'");
  inventory.database.shift();
  await page.locator("#refresh-now").click();
  await expect(expansion).toHaveCount(0);
  await expect(toggle).toHaveCount(0);
});

test("MySQL details survive estimated start jitter and keep the latest cancellation identity", async ({ page }) => {
  const inventory = structuredClone(dashboard.sessions);
  const query = {
    service: "mysql", watch: "queries", engine: "mysql", id: 7, user: "app",
    query: "SELECT slow()", elapsed_seconds: 600, can_kill: true,
    identity: "7:abcd:20:10000", display_identity: "7:abcd:20:10000",
  };
  inventory.database = [query];
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, sessions: inventory } }));
  await page.reload();
  const row = page.locator(".db-query-row");
  const expansion = page.locator(".db-query-expansion");
  await row.locator("[data-db-query-expand]").click();
  await expect(expansion).toContainText("SELECT slow()");
  const detailID = await expansion.getAttribute("id");
  // MySQL's whole-second elapsed time moves the estimated start slightly.
  query.identity = "7:abcd:20:10500";
  query.elapsed_seconds += 30;
  await page.locator("#refresh-now").click();
  await expect(row.locator("[data-db-query-kill]")).toHaveAttribute("data-db-query-identity", query.identity);
  await expect(expansion).toHaveAttribute("id", detailID);
  // A replacement with the same SQL and connection still starts collapsed.
  query.identity = "7:abcd:20:20000";
  query.display_identity = query.identity;
  await page.locator("#refresh-now").click();
  await expect(expansion).toHaveCount(0);
  await expect(row.locator("[data-db-query-expand]")).toHaveAttribute("aria-expanded", "false");
});

test("database details distinguish sources, PIDs and missing identity and render SQL as text", async ({ page }) => {
  const inventory = structuredClone(dashboard.sessions);
  inventory.database = [
    { ...inventory.database[1], service: "one", query: "SELECT '<img src=x onerror=alert(1)>'" },
    { ...inventory.database[1], service: "two", engine: "mysql", os_tid: undefined, identity: "", query: "SELECT 'second'" },
  ];
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, sessions: inventory } }));
  await page.reload();
  const table = page.locator(".db-queries-table");
  const toggles = table.locator("[data-db-query-expand]");
  await toggles.nth(0).click();
  await toggles.nth(1).click();
  const expansions = table.locator(".db-query-expansion");
  await expect(expansions).toHaveCount(2);
  expect(await toggles.nth(0).getAttribute("aria-controls")).not.toBe(await toggles.nth(1).getAttribute("aria-controls"));
  await expect(expansions.first()).toContainText("Backend PID");
  await expect(expansions.first()).not.toContainText("OS TID");
  await expect(expansions.first().locator("code")).toContainText("<img src=x onerror=alert(1)>");
  await expect(expansions.locator("img")).toHaveCount(0);
  await expect(expansions.last().locator(".runtime-grid > div").filter({ hasText: /^OS TID/ })).toHaveText("OS TID—");
  await page.locator("#refresh-now").click();
  await expect(expansions).toHaveCount(1);
  await expect(expansions.first()).toContainText("Backend PID");
  const results = await new AxeBuilder({ page }).include("#db-query-block").withTags(["wcag2a", "wcag2aa", "wcag22aa"]).analyze();
  expect(results.violations.map(({ id, nodes }) => ({ id, targets: nodes.map((n) => n.target) }))).toEqual([]);
});

test("database summary values stay on one line and details use the full width", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 });
  const table = page.locator(".db-queries-table");
  const row = table.locator(".db-query-row").first();
  const wrapped = await row.evaluate(tr => [...tr.cells].filter(cell => {
    const walker = document.createTreeWalker(cell, NodeFilter.SHOW_TEXT);
    for (let text = walker.nextNode(); text; text = walker.nextNode()) {
      if (!text.textContent.trim() || text.parentElement.closest(".visually-hidden")) continue;
      const range = document.createRange(); range.selectNodeContents(text);
      if (new Set([...range.getClientRects()].map(rect => Math.round(rect.top))).size > 1) return true;
    }
    return false;
  }).map(cell => cell.innerText));
  expect(wrapped).toEqual([]);
  await row.locator("[data-db-query-expand]").click();
  const sql = await table.locator(".db-query-text").boundingBox();
  const bounds = await table.boundingBox();
  expect(sql.width).toBeGreaterThan(bounds.width * .95);
  expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBeLessThanOrEqual(1);
});

test("a database source that cannot list statements says why", async ({ page }) => {
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard,
    sessions: {
      sources: [
        { kind: "database", service: "mariadb", check: "alert-if-query-long-running", state: "unavailable", message: "access denied for user sermo" },
        { kind: "database", service: "db", check: "pg-queries", state: "collecting" },
      ],
    },
  } }));
  await page.reload();
  await expect(page.locator("#sessions-section")).toBeVisible();
  await expect(page.getByRole("table", { name: "Current SSH, tmux, screen and SMB sessions" })).toBeHidden();
  const queries = page.getByRole("table", { name: "Running database statements" });
  await expect(queries.locator("tr", { hasText: "access denied for user sermo" })).toContainText("unavailable");
  await expect(queries.locator("tr", { hasText: "pg-queries" })).toContainText("Waiting for a sample");
  await expect(queries.locator("[data-db-query-key]")).toHaveCount(0);
});

test("a guest sees database statements without kill buttons", async ({ page }) => {
  await page.route("**/api/whoami", (route) => route.fulfill({ json: { can_act: false, role: "viewer", auth: true } }));
  await page.reload();
  const queries = page.getByRole("table", { name: "Running database statements" });
  await expect(queries.locator("tbody tr")).toHaveCount(3);
  await expect(queries.locator("[data-db-query-kill]")).toHaveCount(0);
  await expect(queries.locator("tbody tr").first()).toContainText("read-only");
});

for (const scenario of [
  { mode: "query", tick: false, okLabel: "cancel query" },
  { mode: "connection", tick: true, okLabel: "kill connection" },
]) {
  test(`killing a database statement posts mode=${scenario.mode}`, async ({ page }) => {
    let killRequest = null;
    await page.route("**/api/services/mariadb/db-queries/alert-if-query-long-running/kill**", async (route) => {
      killRequest = route.request();
      await route.fulfill({ json: { ok: true, message: "statement cancelled" } });
    });
    const queries = page.getByRole("table", { name: "Running database statements" });
    const kill = queries.getByRole("button", { name: "Kill mariadb statement 36762377 of tac_prod" });
    await expect(kill).toHaveText("✕");
    await kill.click();
    await expect(queries.locator(".db-query-expansion")).toHaveCount(0);
    const dialog = page.locator("#simple-confirm");
    await expect(dialog).toBeVisible();
    await expect(page.locator("#simple-confirm-title")).toHaveText("Cancel mariadb statement 36762377?");
    await expect(page.locator("#simple-confirm-message")).toContainText("tac_prod on tac_prod");
    await expect(page.locator("#simple-confirm-detail")).toContainText("SELECT ga.geoare_id");
    await expect(page.locator("#simple-confirm-ok")).toHaveText("cancel query");
    if (scenario.tick) await page.locator("#simple-confirm-choice").check();
    await expect(page.locator("#simple-confirm-ok")).toHaveText(scenario.okLabel);
    await page.locator("#simple-confirm-ok").click();
    await expect.poll(() => killRequest !== null).toBe(true);
    const url = new URL(killRequest.url());
    expect(killRequest.method()).toBe("POST");
    expect(`${url.pathname}${url.search}`).toBe(`/api/services/mariadb/db-queries/alert-if-query-long-running/kill?id=36762377&identity=36762377%3A279932773&mode=${scenario.mode}`);
    expect(killRequest.headers()["x-sermo-csrf"]).toBe("1");
    expect(killRequest.headers()["x-sermo-generation"]).toBe("7");
    await expect(page.locator("#err")).toContainText("statement cancelled");
  });
}

test("a rejected database kill reports the daemon's reason", async ({ page }) => {
  await page.route("**/api/services/db/db-queries/pg-queries/kill**", (route) => route.fulfill({
    status: 409, json: { ok: false, message: "the statement is no longer running; refresh the list" },
  }));
  await page.getByRole("button", { name: "Kill postgres statement 4711 of reporting" }).click();
  // The choice resets for every confirmation.
  await expect(page.locator("#simple-confirm-choice")).not.toBeChecked();
  await page.locator("#simple-confirm-ok").click();
  await expect(page.locator("#err")).toContainText("no longer running");
});

test("database statements distinguish thread and total CPU, with memory and IO columns", async ({ page }, testInfo) => {
  test.skip(testInfo.project.name === "mobile", "desktop columns");
  await page.setViewportSize({ width: 1440, height: 1000 });
  const queries = page.getByRole("table", { name: "Running database statements" });
  // The header's own text, without the sort indicator or the hidden actions label.
  const headers = await queries.locator("thead th").evaluateAll((cells) =>
    cells.map((cell) => (cell.firstChild && cell.firstChild.nodeType === Node.TEXT_NODE ? cell.firstChild.textContent.trim() : "")));
  expect(headers.filter(Boolean)).toEqual(["Type", "User", "DB", "ID", "State", "Running", "CPU thread", "CPU total", "Memory", "IO R/W"]);
  const row = queries.locator("tbody tr", { hasText: "36762377" });
  await expect(row.locator(".db-col-cpu")).toContainText("12.5");
  await expect(row.locator(".db-col-cpu-thread")).toBeVisible();
  await expect(row.locator(".db-col-cpu-thread")).toContainText("100%");
  await expect(row.locator(".db-col-cpu-thread [title]")).toHaveAttribute("title", "100% of one logical CPU");
  await expect(row.locator(".db-col-cpu [title]")).toHaveAttribute("title", "12.5% of host CPUs");
  await expect(row.locator(".db-col-memory")).toContainText("KiB");
  await expect(row.locator(".db-col-io")).toContainText("/");
  // A statement that was not measured reads a dash, not zero.
  await expect(queries.locator("tbody tr", { hasText: "4711" }).locator(".db-col-cpu")).toHaveText("—");
  await expect(queries.locator("tbody tr", { hasText: "4711" }).locator(".db-col-cpu-thread")).toHaveText("—");
});

test("database thread CPU sorts independently and distinguishes idle from unknown readings", async ({ page }) => {
  const inventory = structuredClone(dashboard.sessions);
  // One idle reading omits its zero-valued fields, as the Go JSON encoder does.
  inventory.database[2].cpu_ready = true;
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, sessions: inventory } }));
  await page.reload();
  await page.setViewportSize({ width: 1440, height: 1000 });
  const table = page.locator(".db-queries-table");
  const rows = table.locator(".db-query-row");
  await expect(rows.filter({ hasText: "812" }).locator(".db-col-cpu-thread")).toHaveText("0%");
  await expect(rows.filter({ hasText: "4711" }).locator(".db-col-cpu-thread")).toHaveText("—");
  await table.locator('th[data-sort="cpu_thread"]').click();
  await table.locator('th[data-sort="cpu_thread"]').click();
  await expect(rows.locator(".db-col-id")).toHaveText(["36762377", "812", "4711"]);
  await rows.first().locator("td").nth(5).click();
  await page.setViewportSize({ width: 390, height: 844 });
  const field = table.locator(".db-query-detail .runtime-grid > div").filter({ hasText: /^CPU thread/ });
  await expect(field).toBeVisible();
  await expect(field).toContainText("100%");
  await expect(rows.first().locator(".db-col-cpu-thread")).toBeHidden();
});

test("a resource threshold highlights a SQL statement without calling it long-running", async ({ page }) => {
  const inventory = structuredClone(dashboard.sessions);
  inventory.database[0].long = false;
  inventory.database[0].elapsed_seconds = 10;
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, sessions: inventory } }));
  await page.reload();
  const row = page.locator(".db-query-row", { hasText: "36762377" });
  await expect(row).toHaveClass(/row-warning/);
  await expect(row.locator("td").nth(5)).toHaveText("10s");
  await expect(row.locator("td").nth(5).locator(".lvl-warning")).toHaveCount(0);
});

test("a database kill shows killing in place until the statement leaves the list", async ({ page }) => {
  let release = null;
  await page.route("**/api/services/mariadb/db-queries/alert-if-query-long-running/kill**", async (route) => {
    await new Promise((resolve) => { release = resolve; });
    await route.fulfill({ json: { ok: true, message: "kill query: cancelled mariadb query 36762377" } });
  });
  const queries = page.getByRole("table", { name: "Running database statements" });
  const row = queries.locator("tbody tr", { hasText: "36762377" });
  await queries.getByRole("button", { name: "Kill mariadb statement 36762377 of tac_prod" }).click();
  await page.locator("#simple-confirm-ok").click();
  // In flight: the button gives way to a status, like a service operation.
  await expect(row.getByRole("status")).toHaveText("killing…");
  await expect(row.locator("[data-db-query-kill]")).toHaveCount(0);
  await expect.poll(() => release !== null).toBe(true);
  release();
  await expect(page.locator("#err")).toContainText("cancelled mariadb query 36762377");
  // The daemon still lists it until its next sample: it keeps saying so.
  await expect(row.getByRole("status")).toHaveText("killing…");
  // Once the inventory no longer lists it, the row and its status are gone.
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard,
    sessions: { ...dashboard.sessions, database: dashboard.sessions.database.filter((query) => query.id !== 36762377) },
  } }));
  await page.reload();
  await expect(queries.locator("tbody tr", { hasText: "36762377" })).toHaveCount(0);
});

test("a failed database kill gives the button back", async ({ page }) => {
  await page.route("**/api/services/db/db-queries/pg-queries/kill**", (route) => route.fulfill({
    status: 409, json: { ok: false, message: "the statement is no longer running; refresh the list" },
  }));
  const kill = page.getByRole("button", { name: "Kill postgres statement 4711 of reporting" });
  await kill.click();
  await page.locator("#simple-confirm-ok").click();
  await expect(page.locator("#err")).toContainText("no longer running");
  await expect(kill).toBeVisible();
});

test("a statement the server is already stopping reads killing, not unavailable", async ({ page }) => {
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard,
    sessions: {
      ...dashboard.sessions,
      database: dashboard.sessions.database.map((query) => (query.id === 36762377 ? { ...query, command: "Killed", can_kill: false, stopping: true } : query)),
    },
  } }));
  await page.reload();
  const row = page.getByRole("table", { name: "Running database statements" }).locator("tbody tr", { hasText: "36762377" });
  await expect(row.getByRole("status")).toHaveText("killing…");
  await expect(row).not.toContainText("unavailable");
});

test("an SSH close shows closing in place while it runs", async ({ page }) => {
  let release = null;
  await page.route("**/api/services/web/sessions/96/close**", async (route) => {
    await new Promise((resolve) => { release = resolve; });
    await route.fulfill({ json: { ok: true, message: "close SSH session ok" } });
  });
  const sessions = page.getByRole("table", { name: "Current SSH, tmux, screen and SMB sessions" });
  const row = sessions.locator("tbody tr", { hasText: "pts/11" });
  await row.locator('[data-ssh-session-pid="96"]').click();
  await page.locator("#simple-confirm-ok").click();
  await expect(row.getByRole("status")).toHaveText("closing…");
  await expect.poll(() => release !== null).toBe(true);
  release();
  await expect(page.locator("#err")).toContainText("close SSH session ok");
  await expect(row.getByRole("status")).toHaveText("closing…");
});

test("phone database statements expand SQL across the table and keep the kill button", async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== "mobile", "phone layout only");
  await page.locator("#db-query-block").scrollIntoViewIfNeeded();
  const queries = page.getByRole("table", { name: "Running database statements" });
  await expect(queries.locator("thead th", { hasText: "Client" })).toHaveCount(0);
  await expect(queries.locator("thead th", { hasText: "ID" })).toBeHidden();
  await expect(queries.locator("thead th", { hasText: "Running" })).toBeVisible();
  await expect(queries.locator("thead th", { hasText: "Query" })).toHaveCount(0);
  await queries.locator("[data-db-query-expand]").first().click();
  const sql = queries.locator(".db-query-text");
  await expect(sql).toBeVisible();
  const sqlBox = await sql.boundingBox();
  const tableBox = await queries.boundingBox();
  expect(sqlBox.width).toBeGreaterThan(tableBox.width * .85);
  await expect(queries.getByRole("button", { name: "Kill mariadb statement 36762377 of tac_prod" })).toBeVisible();
  const scrollWidth = await page.evaluate(() => document.documentElement.scrollWidth);
  expect(scrollWidth).toBeLessThanOrEqual(page.viewportSize().width);
});

test("empty tmux sources use a red state and close the server through the API", async ({ page }) => {
  let emptyCloseRequest = null;
  await page.route("**/api/services/web/terminal-sessions/tmux-empty/close-empty", async (route) => {
    emptyCloseRequest = new URL(route.request().url());
    await route.fulfill({ json: { ok: true, message: "close empty terminal session source ok" } });
  });

  await expect(page.locator("#sessions-count")).toHaveText("7 · 2 notices");
  await expect(page.locator('#session-filters [data-filter="all"]')).toHaveText("all 9 rows");
  await expect(page.locator('#session-filters [data-filter="ssh"]')).toHaveText("ssh 2");
  await expect(page.locator('#session-filters [data-filter="tmux"]')).toHaveText("tmux 3");
  await expect(page.locator('#session-filters [data-filter="screen"]')).toContainText("screen 1");
  await expect(page.locator("#session-rows")).toContainText("No active sessions");
  const emptySource = page.locator("#session-rows tr", { hasText: "tmux-empty" });
  const emptySourceCells = emptySource.locator("td");
  await expect(emptySourceCells.nth(4)).toHaveText("empty");
  await expect(emptySourceCells.nth(4).locator(".target-state")).toHaveClass(/state-empty/);
  await expect(emptySourceCells.nth(6)).toHaveText("—");
  await expect(emptySourceCells.nth(8)).toHaveText("—");
  // screen-root is empty but has no configured socket: no server to kill and
  // nothing to say, so it renders no row at all.
  await expect(page.locator("#session-rows tr", { hasText: "screen-root" })).toHaveCount(0);

  await emptySource.getByRole("button", { name: /^Close the empty tmux server/ }).click();
  await expect(page.locator("#simple-confirm-message")).toContainText("stops only the empty tmux server");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => emptyCloseRequest && emptyCloseRequest.pathname).toBe("/api/services/web/terminal-sessions/tmux-empty/close-empty");
});

test("a screen session with a removed executable offers its verified close", async ({ page }) => {
  const identity = "residual:120:1200:1000:1:99";
  const body = JSON.parse(JSON.stringify(dashboard));
  body.sessions.terminal = [{
    service: "web", check: "screen-root", multiplexer: "screen", user: "root",
    name: "120.residual", state: "residual", identity, can_close: true, pids: [120],
  }];
  let closeRequest = null;
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.route("**/api/services/web/terminal-sessions/screen-root/close**", async (route) => {
    closeRequest = new URL(route.request().url());
    await route.fulfill({ json: { ok: true, message: "screen session closed" } });
  });
  await page.locator("#refresh-now").click();
  const row = page.locator("#session-rows tr", { hasText: "120.residual" });
  await expect(row).toContainText("Executable removed; session server is still running");
  const close = row.getByRole("button", { name: "Close screen session 120.residual of root" });
  await expect(close).toBeEnabled();
  await close.click();
  await expect(page.locator("#simple-confirm-message")).toContainText("all its windows, panes and running programs");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => closeRequest && closeRequest.searchParams.get("identity")).toBe(identity);
});

test("an unknown terminal session state is not shown as active", async ({ page }) => {
  const body = JSON.parse(JSON.stringify(dashboard));
  body.sessions.terminal.push({
    service: "web", check: "tmux-root", multiplexer: "tmux", user: "root",
    name: "pending", state: "unknown", identity: "$9:92", can_close: true,
  });
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.locator("#refresh-now").click();

  const state = page.locator("#session-rows tr", { hasText: "pending" }).locator("td").nth(4);
  await expect(state).toHaveText("unknown");
  await expect(state.locator(".target-state")).toHaveClass(/state-warning/);
});

test("a genuinely idle process reads 0% in both CPU columns", async ({ page }) => {
  // max_core carries omitempty, so a process at exactly 0% sends no field at all.
  // That must read the same as its CPU cell — "0%", a measured zero — not "—", which
  // means "unknown". The two columns are fed by the same sample: if one has a rate,
  // so does the other.
  await page.route("**/api/services/db", async (route) => {
    const body = JSON.parse(JSON.stringify(serviceDetail("db")));
    delete body.processes[0].cpu;
    delete body.processes[0].max_core;
    body.processes[0].has_cpu = true;
    body.processes[0].max_core_exact = true;
    await route.fulfill({ json: body });
  });
  await page.locator("#svc-row-db .row-toggle").click();

  const cells = page.locator('[data-service-detail="db"]')
    .getByRole("table", { name: "Service processes" })
    .locator("tbody tr").first().locator("td");
  await expect(cells.nth(4)).toContainText("0%");
  await expect(cells.nth(5)).toContainText("0%");
});

test("a stray process is named as one instead of reading as the principal", async ({ page }) => {
  // A stray carries the backend seed's role "main": the daemon labels every PID in
  // the unit's control group that way before a selector can name one. Showing that
  // role alone would say this is the service's principal process, which is the
  // opposite of the truth — nothing in the configuration accounts for it.
  await page.route("**/api/services/db", async (route) => {
    const body = JSON.parse(JSON.stringify(serviceDetail("db")));
    body.processes[0].stray = true;
    await route.fulfill({ json: body });
  });
  await page.locator("#svc-row-db .row-toggle").click();

  const cell = page.locator('[data-service-detail="db"]')
    .getByRole("table", { name: "Service processes" })
    .locator("tbody tr").first().locator("td").nth(3);
  await expect(cell).toHaveText("stray");
  await expect(cell.locator("[title]")).toHaveAttribute("title", /claimed by no process selector/);
  await expect(cell.locator("[title]")).toHaveAttribute("title", /stop_policy\.keep_children/);
});

test("an unmeasured busiest core is shown as a bound, not a reading", async ({ page }) => {
  // Below the daemon's thread-sampling floor there is no per-thread measurement, so
  // the process rate stands in as an upper bound and must be marked as one.
  await page.route("**/api/services/db", async (route) => {
    const body = JSON.parse(JSON.stringify(serviceDetail("db")));
    body.processes[0].max_core = body.processes[0].cpu;
    body.processes[0].max_core_exact = false;
    await route.fulfill({ json: body });
  });
  await page.locator("#svc-row-db .row-toggle").click();

  const cell = page.locator('[data-service-detail="db"]')
    .getByRole("table", { name: "Service processes" })
    .locator("tbody tr").first().locator("td").nth(5);
  await expect(cell).toContainText("96.25%");
  // Nothing marks the cell; the tooltip is what says the figure is an upper bound.
  await expect(cell.locator("[title]").first())
    .toHaveAttribute("title", /at most .* not measured per thread/);
});

test("service detail complements the row instead of repeating it", async ({ page }) => {
  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator('[data-service-detail="web"]');
  // The row already names the service and the grid is self-evident, so neither
  // heading survives; the name moved into the grid as the expansion's anchor.
  await expect(detail.getByRole("heading", { name: "General data" })).toHaveCount(0);
  // Pinned as "which heading opens the expansion" rather than "no heading is named
  // after the service": several headings embed the display name through a nested
  // control's aria-label (Preflight's run button among them), so a name-based
  // absence check either matches one of those or, keyed on the service key instead
  // of displayName's "Web server", passes vacuously.
  await expect(detail.locator("h2").first()).toHaveText(/^Graphs/);
  await expect(detail.locator(".runtime-grid > div", { hasText: "Name" }).first()).toContainText("Web server");
  // The process count and the whole-tree totals are grid fields; the lines that
  // restated them above the table are gone.
  await expect(detail.locator(".detail-summary")).toHaveCount(0);
  await expect(detail.locator(".detail-totals")).toHaveCount(0);
  await expect(detail.getByRole("heading", { name: "Processes" })).toBeVisible();
});

// A duplicated General data field and its table column are mutually exclusive at
// every width: exactly one of the pair is on screen, so the reading is never shown
// twice and never lost. The widths are driven here rather than left to the project
// viewports because neither project is wide enough to clear the 1420px breakpoint —
// devices["Desktop Chrome"] is 1280px, already inside compact mode.
test("detail fields appear only where their table column is hidden", async ({ page }) => {
  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator('[data-service-detail="web"]');
  const pairs = [
    { label: "IO R/W", field: ".col-dup-1420", column: "io" },
    { label: "Last event", field: ".col-dup-640", column: "last" },
    { label: "Strays", field: ".col-dup-640", column: "strays" },
  ];
  // One width per band of the responsive rules, with the columns each band still
  // shows spelled out. Asserting the expected column visibility rather than reading
  // it back is what makes the field assertion mean something: derived from the live
  // state, "column hidden so field visible" would hold with the CSS deleted.
  const bands = [
    { width: 1600, shows: ["io", "last", "strays"] }, // full table
    { width: 1200, shows: ["last", "strays"] }, // metric columns retired
    { width: 500, shows: [] }, // Last activity and Strays retired too
  ];
  for (const band of bands) {
    await page.setViewportSize({ width: band.width, height: 900 });
    await expect(detail.locator(".runtime-grid > div").filter({ has: page.getByText("Category", { exact: true }) })).toBeVisible();
    for (const pair of pairs) {
      const at = `${pair.label} at ${band.width}px`;
      const field = detail.locator(`.runtime-grid > ${pair.field}`, { hasText: pair.label });
      const column = page.locator(`.services-table th[data-sort="${pair.column}"]`);
      if (band.shows.includes(pair.column)) {
        await expect(column, `${at}: column expected on screen`).toBeVisible();
        await expect(field, `${at}: column shown, field must not repeat it`).toBeHidden();
      } else {
        await expect(column, `${at}: column expected retired`).toBeHidden();
        await expect(field, `${at}: column hidden, field must carry the reading`).toBeVisible();
      }
    }
  }
});

test("service table re-renders preserve hydrated detail without more requests", async ({ page }) => {
  let detailRequests = 0;
  page.on("request", (request) => {
    if (new URL(request.url()).pathname.startsWith("/api/services/web")) detailRequests++;
  });

  await page.locator("#svc-row-web .row-toggle").click();
  const detail = page.locator('[data-service-detail="web"]');
  await expect(detail.locator('[data-service-metric-check="users"] svg')).toBeVisible();
  await page.waitForTimeout(100);
  const hydratedRequests = detailRequests;

  await page.locator("#svc-search").fill("web");
  await page.waitForTimeout(1100);

  await expect(detail.locator('[data-service-metric-check="users"] svg')).toBeVisible();
  expect(detailRequests).toBe(hydratedRequests);
});

test("a watch detail reads its own activity and says when it could not", async ({ page }) => {
  // The log's recent page belongs to a busier watch; only its own filter
  // reaches the older event of the open one.
  await page.route("**/api/events?**", (route) => {
    const own = new URL(route.request().url()).searchParams.get("watch") === "net-wan";
    return route.fulfill({ json: { events: [own
      ? { id: 1, time: "2026-07-10T09:00:00Z", watch: "net-wan", kind: "firing", severity: "critical", message: "link down" }
      : { id: 9, time: "2026-07-10T12:00:00Z", watch: "disk-root", kind: "firing", severity: "critical", message: "/ used 99.5%" }], has_more: true } });
  });
  const toggle = page.locator("#wat-row-net-wan .row-toggle");
  const detail = page.locator('[id="exp-wat:net-wan"]');
  await toggle.click();
  await expect(detail).toContainText("link down");
  await toggle.click();

  await page.route("**/api/events?**", (route) => route.fulfill({ status: 500, json: { ok: false, message: "store busy" } }));
  await toggle.click();
  await expect(detail).toContainText("Recent activity could not be loaded.");
});

test("a service detail closed while it loads is complete when it opens again", async ({ page }) => {
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route("**/api/services/web", async (route) => {
    await held;
    await route.fulfill({ json: serviceDetail("web") });
  });
  const toggle = page.locator("#svc-row-web .row-toggle");
  const answered = page.waitForResponse((response) => new URL(response.url()).pathname === "/api/services/web");
  await toggle.click();
  await toggle.click();
  release();
  await (await answered).finished();
  await page.evaluate(() => new Promise((resolve) => { requestAnimationFrame(() => requestAnimationFrame(resolve)); }));
  await toggle.click();
  await expect(page.locator('[data-service-detail="web"] [data-service-metric-check="users"] svg')).toBeVisible();
});

test("a service detail open from the start shows the graphs of its own watches", async ({ page }) => {
  const scoped = { name: "web:queue", display_name: "Queue", category: "watch", scope: "service", enabled: true, monitored: true,
    state: "ok", check_type: "count", metrics: [{ name: "value", unit: "", value: 12 }] };
  await page.route("**/api/watches", (route) => route.fulfill({ json: [...watches, scoped] }));
  await page.goto("/#svc:web");
  await page.reload();
  await expect(page.locator('[data-service-detail="web"] [data-service-watch-metric="web:queue"]').first()).toBeVisible();
});

test("notifier test asks for confirmation and posts one named notifier", async ({ page }) => {
  const button = page.locator('[data-notifier-test="ops"]');
  await expect(button).toBeVisible();
  const request = page.waitForRequest((req) => req.method() === "POST" && new URL(req.url()).pathname === "/api/notifiers/ops/test");
  await button.click();
  await expect(page.locator("#simple-confirm")).toBeVisible();
  await page.locator('[data-simple-result="true"]').click();
  expect((await request).headers()["x-sermo-generation"]).toBe("7");
});

// A refresh runs an extra check of everything behind one panel now; the daemon
// waits for it, so the button holds its busy state until the answer and the
// outcome lands in the status line. A 409 carries an outcome that did not
// complete: amber. Only the Watches panel, whose checks run actions, asks first.
for (const scenario of [
  { panel: "applications", path: "/api/applications/refresh", status: 200, body: { ok: true, message: "applications refreshed: 2" }, statusClass: "status-ok" },
  { panel: "libraries", path: "/api/libraries/refresh", status: 200, body: { ok: true, message: "libraries refreshed: 3" }, statusClass: "status-ok" },
  { panel: "watches", path: "/api/watches/refresh", status: 409, body: { ok: false, message: "watches refreshed: 4; not refreshed by the deadline: 1 (hdparm-sda)" }, statusClass: "status-warn", confirm: true },
]) {
  test(`the ${scenario.panel} refresh button runs that panel's checks now`, async ({ page }) => {
    let release;
    const answered = new Promise((resolve) => { release = resolve; });
    await page.route(`**${scenario.path}`, async (route) => {
      await answered;
      await route.fulfill({ status: scenario.status, json: scenario.body });
    });
    const button = page.locator(`[data-refresh-panel="${scenario.panel}"]`);
    await expect(button).toBeVisible();
    await expect(button).toHaveAccessibleName(/now$/);
    const request = page.waitForRequest((req) => req.method() === "POST" && new URL(req.url()).pathname === scenario.path);
    await button.click();
    if (scenario.confirm) {
      await expect(page.locator("#simple-confirm")).toBeVisible();
      await page.locator('[data-simple-result="true"]').click();
    }
    const sent = await request;
    expect(sent.headers()["x-sermo-generation"]).toBe("7");
    expect(sent.headers()["x-sermo-csrf"]).toBe("1");
    await expect(button).toBeDisabled();
    await expect(button).toHaveAttribute("aria-busy", "true");
    release();
    await expect(page.locator("#err")).toHaveText(scenario.body.message);
    await expect(page.locator("#err")).toHaveClass(new RegExp(scenario.statusClass));
    await expect(button).toBeEnabled();
    await expect(button).not.toHaveAttribute("aria-busy", "true");
  });
}

test("cancelling the Watches refresh confirmation sends nothing", async ({ page }) => {
  let posted = false;
  await page.route("**/api/watches/refresh", async (route) => {
    posted = true;
    await route.fulfill({ json: { ok: true, message: "watches refreshed: 1" } });
  });
  await page.locator('[data-refresh-panel="watches"]').click();
  await expect(page.locator("#simple-confirm")).toBeVisible();
  await page.locator('[data-simple-result="false"]').click();
  await expect(page.locator("#simple-confirm")).toBeHidden();
  await expect(page.locator('[data-refresh-panel="watches"]')).toBeEnabled();
  expect(posted).toBe(false);
});

// A single watch is checked now from its expansion, beside its next scheduled
// check: the Watches refresh for one name. It is a real cycle too, so it asks
// first, and the button stays disabled until the answer.
test("a watch's check button runs that one watch now", async ({ page }) => {
  let release;
  const answered = new Promise((resolve) => { release = resolve; });
  await page.route("**/api/watches/refresh**", async (route) => {
    await answered;
    await route.fulfill({ json: { ok: true, message: "watches refreshed: 1 (raid-md9)" } });
  });
  await page.locator("#wat-row-raid-md9 .row-toggle").click();
  const button = page.locator('[id="exp-wat:raid-md9"] [data-watch-action="check"]');
  await expect(button).toBeEnabled();
  await expect(button).toHaveAccessibleName("Check watch RAID md9 now");
  const request = page.waitForRequest((req) => req.method() === "POST" && new URL(req.url()).pathname === "/api/watches/refresh");
  await button.click();
  await expect(page.locator("#simple-confirm")).toBeVisible();
  await expect(page.locator("#simple-confirm")).toContainText("Check watch RAID md9 now?");
  await page.locator('[data-simple-result="true"]').click();
  const sent = await request;
  expect(new URL(sent.url()).searchParams.getAll("name")).toEqual(["raid-md9"]);
  expect(sent.headers()["x-sermo-generation"]).toBe("7");
  expect(sent.headers()["x-sermo-csrf"]).toBe("1");
  await expect(button).toBeDisabled();
  release();
  await expect(page.locator("#err")).toHaveText("watches refreshed: 1 (raid-md9)");
  await expect(page.locator("#err")).toHaveClass(/status-ok/);
  await expect(button).toBeEnabled();
});

test("cancelling a watch's check sends nothing, and a paused watch's is disabled", async ({ page }) => {
  let posted = false;
  await page.route("**/api/watches/refresh**", async (route) => {
    posted = true;
    await route.fulfill({ json: { ok: true, message: "watches refreshed: 1" } });
  });
  await page.locator("#wat-row-raid-md9 .row-toggle").click();
  await page.locator('[id="exp-wat:raid-md9"] [data-watch-action="check"]').click();
  await expect(page.locator("#simple-confirm")).toBeVisible();
  await page.locator('[data-simple-result="false"]').click();
  await expect(page.locator("#simple-confirm")).toBeHidden();
  expect(posted).toBe(false);
  // A paused watch skips its checks, so an extra one would check nothing.
  await page.locator("#wat-row-firewall-paused .row-toggle").click();
  await expect(page.locator('[id="exp-wat:firewall-paused"] [data-watch-action="check"]')).toBeDisabled();
  await page.locator("#wat-row-legacy-watch .row-toggle").click();
  await expect(page.locator('[id="exp-wat:legacy-watch"]')).toContainText("Next check");
  await expect(page.locator('[id="exp-wat:legacy-watch"] [data-watch-action="check"]')).toHaveCount(0);
  // The row itself keeps its actions: the column is no wider than before.
  await expect(page.locator('#wat-row-raid-md9 [data-watch-action="check"]')).toHaveCount(0);
});

test("a guest gets no refresh buttons", async ({ page }) => {
  await page.route("**/api/whoami", (route) => route.fulfill({ json: { can_act: false, role: "viewer", auth: true } }));
  await page.reload();
  await expect(page.locator("#app-row-postgres")).toBeVisible();
  // The toolbars that carry a refresh for an admin are drawn without one.
  for (const search of ["#watch-search", "#app-search", "#library-search"]) await expect(page.locator(search)).toBeVisible();
  await expect(page.locator("[data-refresh-panel]")).toHaveCount(0);
  await page.locator("#wat-row-raid-md9 .row-toggle").click();
  await expect(page.locator('[id="exp-wat:raid-md9"]')).toContainText("Next check");
  await expect(page.locator('[data-watch-action="check"]')).toHaveCount(0);
});

test("a service's stray count is diagnostic only", async ({ page }) => {
  // The count is only shown when it is not zero: a dash everywhere else would make
  // three leaked processes indistinguishable from a healthy service at a glance.
  // It offers no action of its own: a stop or restart is what terminates them.
  await page.setViewportSize({ width: 1600, height: 900 });
  const cell = page.locator('#svc-row-stale [data-col="strays"]');
  await expect(cell).toHaveText("3");
  const count = cell.locator("[title]");
  await expect(count).toHaveAttribute("title", /no configured selector claims; a stop or restart terminates them unless the service keeps its children \(stop_policy\.keep_children\)/);
  await expect(count).not.toHaveAttribute("title", /reap/);
  await expect(cell.getByRole("button")).toHaveCount(0);
  await expect(page.locator('#svc-row-web [data-col="strays"]')).toContainText("—");
});

async function openUnownedProcesses(page) {
  await page.locator("#wat-row-unowned-procs .row-toggle").click();
  const detail = page.locator('[id="exp-wat:unowned-procs"]');
  const table = detail.getByRole("table", { name: "Unowned processes" });
  await expect(table).toBeVisible();
  return { detail, table };
}

test("an unowned_processes watch lists its processes with a kill button per authorized row", async ({ page }) => {
  await page.setViewportSize({ width: 1600, height: 900 });
  const row = page.locator("#wat-row-unowned-procs");
  // The profile columns come from the watch's readings.
  await expect(row).toContainText("312");
  await expect(row).toContainText("dpkg");
  const { table } = await openUnownedProcesses(page);
  await expect(table.locator("thead th")).toHaveText(["PID", "CMD", "User", "Reason", "CPU", "Mem", "Action"]);
  const rows = table.locator("tbody tr");
  await expect(rows).toHaveCount(2);
  // Rows keep the daemon's order (sorted by pid).
  await expect(rows.nth(0)).toContainText("310");
  await expect(rows.nth(0)).toContainText("/usr/local/sbin/agent");
  await expect(rows.nth(0)).toContainText("no unit accounts for the process");
  await expect(rows.nth(1)).toContainText("4242");
  await expect(rows.nth(1)).toContainText("deploy");
  await expect(rows.nth(1)).toContainText("/opt/tools/miner");
  await expect(rows.nth(1)).toContainText("50 MiB");
  // Only the row the daemon may signal gets a button; the other says why not.
  await expect(table.locator("[data-watch-process-kill]")).toHaveCount(1);
  const kill = table.getByRole("button", { name: "Kill process 4242 of deploy" });
  await expect(kill).toHaveText("✕");
  await expect(kill).toHaveAttribute("data-watch-process-watch", "unowned-procs");
  await expect(kill).toHaveAttribute("data-watch-process-start-ticks", "987654");
  const unavailable = rows.nth(0).locator("td").last().locator("span");
  await expect(unavailable).toHaveText("unavailable");
  await expect(unavailable).toHaveAttribute("title", "no kill selector authorizes root processes");
});

for (const scenario of [
  { escalate: false, tick: false },
  { escalate: true, tick: true },
]) {
  test(`killing an unowned process posts escalate=${scenario.escalate}`, async ({ page }) => {
    let killRequest = null;
    await page.route("**/api/watches/unowned-procs/processes/4242/kill**", async (route) => {
      killRequest = route.request();
      await route.fulfill({ json: { ok: true, message: "SIGTERM sent" } });
    });
    const { table } = await openUnownedProcesses(page);
    await table.getByRole("button", { name: "Kill process 4242 of deploy" }).click();
    await expect(page.locator("#simple-confirm")).toBeVisible();
    await expect(page.locator("#simple-confirm-title")).toHaveText("Kill process 4242?");
    await expect(page.locator("#simple-confirm-message")).toContainText("deploy /opt/tools/miner, listed as no package owns the executable");
    await expect(page.locator("#simple-confirm-message")).toContainText("SIGTERM");
    await expect(page.locator("#simple-confirm-choice-label")).toContainText("Escalate to SIGKILL");
    await expect(page.locator("#simple-confirm-choice")).not.toBeChecked();
    if (scenario.tick) await page.locator("#simple-confirm-choice").check();
    await expect(page.locator("#simple-confirm-ok")).toHaveText("kill");
    await page.locator("#simple-confirm-ok").click();
    await expect.poll(() => killRequest !== null).toBe(true);
    const url = new URL(killRequest.url());
    expect(killRequest.method()).toBe("POST");
    expect(`${url.pathname}${url.search}`).toBe(`/api/watches/unowned-procs/processes/4242/kill?start_ticks=987654&escalate=${scenario.escalate}`);
    expect(killRequest.headers()["x-sermo-csrf"]).toBe("1");
    expect(killRequest.headers()["x-sermo-generation"]).toBe("7");
    await expect(page.locator("#err")).toContainText("SIGTERM sent");
  });
}

test("a phone keeps the predicate values and why a process is unowned", async ({ page }) => {
  await page.route("**/api/watches", (route) => route.fulfill({ json: watches.map((watch) => (
    watch.name === "unowned-procs" ? { ...watch, conditions: [{ field: "violation_count", op: ">", value: "0" }] } : watch
  )) }));
  await page.setViewportSize({ width: 412, height: 915 });
  await refreshDashboard(page);
  const { detail, table } = await openUnownedProcesses(page);
  const predicates = detail.getByRole("table", { name: "Check predicates" });
  await expect(predicates.locator("th:visible")).toHaveText(["Field", "Op", "Value"]);
  await expect(table.locator("th:visible")).toHaveText(["PID", "CMD", "Reason", "Action"]);
  expect(await splitWordsIn(page, ".watch-process-table")).toEqual([]);
  expect(await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth)).toBe(0);
});

test("declining the process kill confirmation signals nothing", async ({ page }) => {
  let posted = 0;
  page.on("request", (req) => {
    if (req.method() === "POST" && new URL(req.url()).pathname.endsWith("/kill")) posted += 1;
  });
  const { table } = await openUnownedProcesses(page);
  await table.getByRole("button", { name: "Kill process 4242 of deploy" }).click();
  await expect(page.locator("#simple-confirm")).toBeVisible();
  await page.locator('[data-simple-result="false"]').click();
  await delay(100);
  expect(posted).toBe(0);
  await expect(table.getByRole("button", { name: "Kill process 4242 of deploy" })).toBeVisible();
});

test("a rejected process kill reports the daemon's reason", async ({ page }) => {
  await page.route("**/api/watches/unowned-procs/processes/4242/kill**", (route) => route.fulfill({
    status: 409, json: { ok: false, message: "the process is no longer listed; refresh and try again" },
  }));
  const { table } = await openUnownedProcesses(page);
  await table.getByRole("button", { name: "Kill process 4242 of deploy" }).click();
  await page.locator("#simple-confirm-ok").click();
  await expect(page.locator("#err")).toContainText("no longer listed");
  // A failed kill gives the button back instead of leaving a stuck badge.
  await expect(table.getByRole("button", { name: "Kill process 4242 of deploy" })).toBeVisible();
});

test("a guest sees unowned processes without kill buttons", async ({ page }) => {
  await page.route("**/api/whoami", (route) => route.fulfill({ json: { can_act: false, role: "viewer", auth: true } }));
  await page.reload();
  const { table } = await openUnownedProcesses(page);
  await expect(table.locator("tbody tr")).toHaveCount(2);
  await expect(table.locator("[data-watch-process-kill]")).toHaveCount(0);
  await expect(table.locator("tbody tr").nth(1)).toContainText("read-only");
  await expect(table.locator("tbody tr").nth(0)).toContainText("read-only");
});

test("libraries inventory is visible and searchable", async ({ page }) => {
  await expect(page.locator("#library-row-openssl")).toBeVisible();
  await page.locator("#library-search").fill("OpenSSL");
  await expect(page.locator("#library-row-openssl")).toBeVisible();
  await page.locator("#library-row-openssl .row-toggle").click();
  await expect(page.locator("#library-row-openssl")).toContainText("OpenSSL");
  await expect(page.locator("#exp-lib\\:openssl")).toContainText("/usr/lib64/libssl.so");
});

test("application and library inventories filter, group, sort, and expand", async ({ page }) => {
  await page.locator("#app-category").selectOption("data");
  await expect(page.locator("#app-row-postgres")).toBeVisible();
  await expect(page.locator("#app-row-nginx")).toBeHidden();
  await page.locator("#app-category").selectOption("all");
  await page.locator("#app-group-toggle").click();
  await expect(page.locator("#app-rows .group-row")).toHaveCount(2);
  await page.locator('#app-rows [data-group-name="data"]').click();
  await expect(page.locator("#app-row-postgres")).toBeHidden();
  await page.locator("#app-groups-toggle").click();
  await expect(page.locator("#app-row-nginx")).toBeHidden();
  await page.locator("#app-groups-toggle").click();
  await expect(page.locator("#app-row-postgres")).toBeVisible();
  await page.locator('#apps-section th[data-sort="version"]').click();
  await expect(page.locator('#apps-section th[data-sort="version"]')).toHaveAttribute("aria-sort", "ascending");
  const postgresToggle = page.locator("#app-row-postgres .row-toggle");
  await postgresToggle.click();
  await expect(postgresToggle).toHaveAttribute("aria-expanded", "true");
  await expect(postgresToggle).toHaveAttribute("aria-controls", "exp-app:postgres");
  await expect(page.locator('[id="exp-app:postgres"]')).toContainText("16.3");

  await page.locator('#library-filters [data-filter="warning"]').click();
  await expect(page.locator("#library-row-zlib")).toBeVisible();
  await expect(page.locator("#library-row-openssl")).toBeHidden();
  await page.locator('#library-filters [data-filter="all"]').click();
  await page.locator("#library-group-toggle").click();
  await expect(page.locator("#library-rows .group-row")).toHaveCount(2);
  await page.locator('#library-rows [data-group-name="compression"]').click();
  await expect(page.locator("#library-row-zlib")).toBeHidden();
  await page.locator("#library-groups-toggle").click();
  await expect(page.locator("#library-row-openssl")).toBeHidden();
  await page.locator("#library-groups-toggle").click();
  await expect(page.locator("#library-row-zlib")).toBeVisible();
  await page.locator('#libraries-section th[data-sort="version"]').click();
  await expect(page.locator('#libraries-section th[data-sort="version"]')).toHaveAttribute("aria-sort", "ascending");
});

test("application deep links expand after its inventory renders", async ({ page }) => {
  await page.goto("/#app:postgres");
  await expect(page.locator('[id="exp-app:postgres"]')).toContainText("16.3");
});

test("monitor toggles send one request even on a double click", async ({ page }) => {
  let servicePosts = 0;
  await page.route("**/api/services/web/unmonitor", async (route) => {
    servicePosts += 1;
    await delay(400);
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ ok: true, message: "unmonitored" }) });
  });
  let watchPosts = 0;
  await page.route("**/api/watches/process-queue/unmonitor", async (route) => {
    watchPosts += 1;
    await delay(400);
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ ok: true, message: "unmonitored" }) });
  });

  const unmonitor = webButton(page, "unmonitor");
  await unmonitor.click();
  await unmonitor.click({ force: true }).catch(() => {});
  const watchButton = page.locator('#wat-row-process-queue [data-watch-action="unmonitor"]');
  await watchButton.click();
  await watchButton.click({ force: true }).catch(() => {});

  await page.waitForTimeout(600);
  expect(servicePosts).toBe(1);
  expect(watchPosts).toBe(1);
});

test("monitor toggle stays guarded until the follow-up refresh lands", async ({ page }) => {
  let posts = 0;
  await page.route("**/api/services/web/unmonitor", async (route) => {
    posts += 1;
    await delay(200);
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify({ ok: true, message: "unmonitored" }) });
  });
  await page.route("**/api/dashboard**", async (route) => {
    await delay(800);
    await route.fulfill({ status: 200, contentType: "application/json", body: JSON.stringify(dashboard) });
  });

  const button = page.locator('#svc-row-web [data-service-action="unmonitor"]');
  await button.click();
  // Response has landed but the follow-up dashboard reload is still in flight;
  // an unrelated re-render must not re-enable the button early.
  await page.waitForTimeout(400);
  await page.locator("#svc-search").fill("web");
  await button.click({ force: true }).catch(() => {});
  await page.waitForTimeout(1200);
  expect(posts).toBe(1);
});

test("a reload event paints the activity cell as info like the events table", async ({ page }) => {
  await page.clock.setFixedTime(new Date("2026-07-10T12:00:00Z"));
  await page.reload();
  await expect(page.locator("#svc-row-db .activity-time")).toHaveClass(/activity-info/);
});

test("a failing services list alone does not dim the dashboard as disconnected", async ({ page }) => {
  const error = { status: 500, contentType: "application/json", body: JSON.stringify({ message: "boom" }) };
  await page.route("**/api/dashboard**", (route) => route.fulfill(error));
  await page.route("**/api/services", (route) => route.fulfill(error));

  await page.locator("#refresh-now").click();
  await expect(page.locator("#daemon-backend")).toHaveText("systemd");
  await expect(page.locator("body")).not.toHaveClass(/disconnected/);
  await expect(page.locator("#svc-row-web")).toBeVisible();
  await expect(page.locator("#err")).toContainText("keeping the last known list");

  // A cold load (no list ever rendered) must not claim it is keeping one.
  await page.goto("/");
  await expect(page.locator("#err")).toContainText("services unavailable");
  await expect(page.locator("#err")).not.toContainText("keeping the last known list");
});

test("a partial refresh leaves the result of the action that asked for it", async ({ page }) => {
  await page.route("**/api/libraries", (route) => route.fulfill({ status: 500, json: { message: "boom" } }));
  await page.route("**/api/notifiers/ops/test", (route) => route.fulfill({ json: { ok: true, message: "test notification sent" } }));
  await page.locator('[data-notifier-test="ops"]').click();
  const refreshed = page.waitForResponse((response) => new URL(response.url()).pathname === "/api/libraries");
  await page.locator('[data-simple-result="true"]').click();
  await (await refreshed).finished();
  await page.evaluate(() => new Promise((resolve) => { setTimeout(resolve, 200); }));
  await expect(page.locator("#err")).toHaveText("test notification sent");
});

test("daemon metrics use decimal byte rates and grouped counts", async ({ page }) => {
  // Sizes stay IEC binary (KiB, 1024); rates are SI decimal (KB/s, 1000).
  await expect(page.locator("#daemon-io-live")).toHaveText("2.05 KB/s");
  await expect(page.locator("#daemon-memory-live")).toContainText("1 MiB");
  await expect(page.locator("#daemon-fds")).toHaveText("12,345");
});

test("a late daemon metrics answer never fills another window's charts", async ({ page }) => {
  const answer = (value) => ({ ...dashboard.daemon_metrics, cpu: {
    unit: "%", summary: { count: 1, avg: value, min: value, max: value },
    points: [{ start: new Date(Date.now() - 60 * 1000).toISOString(), n: 1, avg: value, min: value, max: value }],
  } });
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route("**/api/daemon/metrics**", async (route) => {
    const hour = new URL(route.request().url()).searchParams.get("since") === "1h";
    if (hour) await held;
    await route.fulfill({ json: answer(hour ? 11 : 77) });
  });
  const pick = (win) => page.locator(`#daemon-metric-windows [data-window-value="${win}"]`).click();
  const grid = page.locator("#daemon-metric-grid");
  await pick("1h");
  await pick("168h");
  await expect(grid).toContainText("avg 77%");
  const late = page.waitForResponse((response) => response.url().includes("since=1h"));
  release();
  await (await late).finished();
  await page.evaluate(() => new Promise((resolve) => { requestAnimationFrame(() => resolve()); }));
  await expect(grid).toContainText("avg 77%");

  // A window that cannot be read must not keep the previous one's charts.
  await page.route("**/api/daemon/metrics**", (route) => route.fulfill({ status: 500, json: { message: "down" } }));
  await pick("720h");
  await expect(grid).toContainText("Failed to load CPU");
  await expect(grid).not.toContainText("avg 77%");
});

test("the dashboard dims as disconnected when every endpoint fails", async ({ page }) => {
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, ready: { ...dashboard.ready, panic: true } } }));
  await refreshDashboard(page);
  await expect(page.locator("#panic-banner")).toBeVisible();

  const error = { status: 500, contentType: "application/json", body: JSON.stringify({ message: "down" }) };
  await page.route("**/api/**", (route) => route.fulfill(error));
  await page.route("**/readyz**", (route) => route.fulfill(error));
  await page.route("**/livez**", (route) => route.fulfill(error));

  await page.locator("#refresh-now").click();
  await expect(page.locator("body")).toHaveClass(/disconnected/);
  await expect(page.locator("#err")).toContainText("Disconnected");
  // The header still names the host that went away.
  await expect(page.locator("#host-name")).toHaveText("fixture");
  await expect(page.locator("#host-status .stat-uptime")).toHaveText("up 24h");
  // An unanswered poll does not end panic mode.
  await expect(page.locator("#panic-banner")).toBeVisible();
});

test("graph selections remain isolated per service", async ({ page }) => {
  for (const name of ["web", "db"]) {
    await page.locator("#target-search").fill(`service: ${name}`);
    await page.locator("#target-search").press("Enter");
    await expect(page.locator(`[data-service-detail="${name}"]`)).toBeVisible();
  }

  const webDetail = page.locator('[data-service-detail="web"]');
  const dbDetail = page.locator('[data-service-detail="db"]');
  await webDetail.locator('[data-window-kind="setMetricWin"][data-window-value="1h"]').click();
  await dbDetail.locator('[data-window-kind="setMetricWin"][data-window-value="168h"]').click();

  await expect(webDetail.locator('[data-window-value="1h"]')).toHaveAttribute("aria-pressed", "true");
  await expect(dbDetail.locator('[data-window-value="168h"]')).toHaveAttribute("aria-pressed", "true");
  const saved = await page.evaluate(() => JSON.parse(localStorage.getItem("sermo-ui-state")));
  expect(saved.serviceMetricStates.web.window).toBe("1h");
  expect(saved.serviceMetricStates.db.window).toBe("168h");
});

// The server no longer answers an API 401 with WWW-Authenticate, so a poll that
// loses its credential can no longer make the browser raise a modal password
// box on its own. The dashboard goes to the /login form, which starts a
// session and returns home after a successful login.
test("a 401 from the API navigates to the login route", async ({ page }) => {
  await page.route("**/login", async (route) => {
    await route.fulfill({ status: 200, contentType: "text/html", body: "<title>login reached</title>" });
  });
  await page.route("**/api/**", async (route) => {
    await route.fulfill({
      status: 401,
      contentType: "application/json",
      body: JSON.stringify({ ok: false, message: "authentication required" }),
    });
  });

  // The form carries the fragment on, so the login returns to the same place.
  await page.evaluate(() => { window.location.hash = "events-section"; });
  await page.locator("#menu-toggle").click();
  await page.locator("#reload-btn").click();
  await page.waitForURL(/\/login#events-section$/, { timeout: 15000 });
  expect(new URL(page.url()).pathname).toBe("/login");
});






test("an admin on a cached Basic credential is offered no log out", async ({ page }) => {
  await page.route("**/api/whoami", (route) => route.fulfill({ json: { can_act: true, role: "admin", auth: true, session: false } }));
  await page.reload();
  await page.locator("#menu-toggle").click();
  // The admin group shows once whoami has answered: an admin carries no
  // read-only badge, and the menu no session block.
  await expect(page.locator("#reload-btn")).toBeVisible();
  await expect(page.locator("#me")).toBeEmpty();
  await expect(page.locator("#menu-session")).toBeHidden();
  await expect(page.locator("[data-logout]")).toHaveCount(0);
});

test("an admin logged in on the form can log out", async ({ page }) => {
  await page.route("**/api/whoami", (route) => route.fulfill({ json: { can_act: true, role: "admin", auth: true, session: true } }));
  let logoutPosted = false;
  await page.route("**/logout", async (route) => {
    logoutPosted = route.request().method() === "POST" && route.request().headers()["x-sermo-csrf"] === "1";
    await route.fulfill({ json: { ok: true, message: "logged out" } });
  });
  await page.route("**/login", (route) => route.fulfill({ status: 200, contentType: "text/html", body: "<title>login reached</title>" }));
  await page.reload();

  await page.locator("#menu-toggle").click();
  const logout = page.locator("#menu-session [data-logout]");
  await expect(logout).toHaveText("Log out admin");
  await logout.click();
  await page.waitForURL(/\/login$/, { timeout: 15000 });
  expect(logoutPosted).toBe(true);
});

// The change stream refreshes at any moment, with no click to move the focus.
test("a refresh leaves the focus on the log out button", async ({ page }) => {
  await page.route("**/api/whoami", (route) => route.fulfill({ json: { can_act: true, role: "admin", auth: true, session: true } }));
  await page.reload();
  await page.locator("#menu-toggle").click();
  const logout = page.locator("#menu-session [data-logout]");
  await logout.focus();
  await logout.evaluate((button) => { button.dataset.kept = "1"; });
  const events = page.waitForResponse((response) => new URL(response.url()).pathname === "/api/events");
  await page.evaluate(() => { document.dispatchEvent(new Event("visibilitychange")); });
  await events;
  await expect(logout).toBeFocused();
  await expect(logout).toHaveAttribute("data-kept", "1");
});

test("a session that ends where guests may read takes its controls away", async ({ page }) => {
  let session = true;
  await page.route("**/api/whoami", (route) => route.fulfill({ json: { can_act: session, role: session ? "admin" : "guest", auth: true, session } }));
  await page.reload();
  await expect(page.locator("#svc-row-web [data-service-action]").first()).toBeVisible();
  session = false;
  await refreshDashboard(page);
  await expect(page.locator("#me")).toContainText("log in");
  await expect(page.locator("#svc-row-web [data-service-action]")).toHaveCount(0);
  await expect(page.locator("[data-logout]")).toHaveCount(0);
});

// A row expansion spans every column of an auto-layout table, so its content's
// minimum width used to become the table's: on a phone the process table (a
// truncated command beside two usage bars) was wider than the viewport, the
// services table grew past its panel and the expanded row's action buttons hung
// off its right edge. An expansion must never widen the table it sits in.
test("expanding a service on a phone keeps its action buttons inside the table", async ({ page }, testInfo) => {
  test.skip(testInfo.project.name !== "mobile", "phone layout only");
  // With the host's memory known, each process row renders a memory bar next
  // to its CPU bar, the shape of a real host's process table.
  const body = JSON.parse(JSON.stringify(dashboard));
  body.host_metrics = [{ name: "total_memory", absolute: 536870912, total: 1073741824, percent: 50, ready: true }];
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: body }));
  await page.locator("#refresh-now").click();
  await expect(page.locator('#overview .tile[aria-label^="Host memory:"]')).toContainText("50%");
  const row = page.locator("#svc-row-web");
  await row.locator(".row-toggle").click();
  const detail = page.locator('[data-service-detail="web"]');
  await expect(detail.getByRole("table", { name: "Service processes" })).toBeVisible();

  const box = await page.evaluate(() => {
    const table = document.querySelector(".services-table");
    const cell = document.querySelector("#svc-row-web td.actions");
    const buttons = [...cell.querySelectorAll("button")];
    return {
      tableRight: table.getBoundingClientRect().right,
      panelRight: table.parentElement.getBoundingClientRect().right,
      cellRight: cell.getBoundingClientRect().right,
      buttonRight: Math.max(...buttons.map((b) => b.getBoundingClientRect().right)),
      scrollWidth: document.documentElement.scrollWidth,
      expansionOverflow: (() => { const b = document.querySelector('tr.exp-row[data-exp="svc:web"] > td > .exp-body'); return b.scrollWidth - b.clientWidth; })(),
    };
  });
  expect(box.tableRight).toBeLessThanOrEqual(box.panelRight + 1);
  expect(box.buttonRight).toBeLessThanOrEqual(box.cellRight + 1);
  expect(box.scrollWidth).toBeLessThanOrEqual(page.viewportSize().width + 1);
  // The phone-width bars let the process table fit the expansion outright, so
  // the wrapper's own scroll stays a last resort rather than the normal case.
  expect(box.expansionOverflow).toBeLessThanOrEqual(0);

  await expect(detail.locator('[data-detail-section="checks"] summary')).toBeVisible();
  await expect(detail.locator('[data-detail-section="rules"] summary')).toBeVisible();
  await expect(detail.locator(".detail-checks-table")).toBeHidden();
  await expect(detail.locator(".detail-rules-table")).toBeHidden();
});

test("a check that graded its own failure a warning reads warn, not fail", async ({ page }) => {
  await page.setViewportSize({ width: 1280, height: 900 });
  await page.locator("#svc-row-web .row-toggle").click();
  const table = page.locator("#services-section .detail-checks-table");
  await expect(table).toBeVisible();
  const row = table.locator("tr", { hasText: "smart-sda" });
  await expect(row.locator(".inactive")).toHaveText("warn");
  await expect(row.locator(".bad")).toHaveCount(0);
});

test("a graded event names its level in the event log", async ({ page }) => {
  const row = page.locator("#events-section tr", { hasText: "disk-root" });
  await expect(row.locator(".kind:visible")).toHaveText("Critical");
  await expect(row.locator(".kind:visible")).toHaveClass(/activity-critical/);
  await expect(page.locator("#events-section tr", { hasText: "started" }).locator(".kind:visible")).toHaveText("Action completed");
});

test("event outcomes distinguish recovery, completion, blocking and failure", async ({ page }) => {
  await page.clock.setFixedTime(new Date("2026-07-20T12:00:00Z"));
  const cases = [
    ...["debug", "info", "warning", "error", "critical"].map((severity) => ({
      kind: "recovered", severity, rule: "restart-on-change-version", action: "restart",
      label: "Recovered", tone: "ok",
    })),
    { kind: "action", action: "restart", status: "ok", severity: "critical", label: "Restart completed", tone: "ok" },
    { kind: "suppressed", action: "restart", status: "blocked", label: "Restart blocked", tone: "warn" },
    { kind: "error", action: "restart", status: "failed", label: "Restart failed", tone: "crit" },
    { kind: "error", action: "start", status: "preflight_failed", label: "Start failed", tone: "crit" },
    { kind: "dry-run", action: "restart", severity: "error", label: "Restart · Dry run", tone: "muted" },
    { kind: "action", action: "restart", status: "running", label: "Restart running", tone: "info" },
    { kind: "action", action: "restart", label: "Restart", tone: "muted" },
    { kind: "action", action: "restart", status: "pending", label: "Restart · pending", tone: "muted" },
    { kind: "firing", severity: "warning", label: "Warning", tone: "warn" },
    { kind: "alert", severity: "critical", label: "Critical", tone: "critical" },
    { kind: "firing", label: "Error", tone: "crit" },
  ].map((event, i) => ({ ...event, id: i + 1, time: "2026-07-20T11:58:00Z", message: `Outcome ${i}: guard, command or check diagnostic.` }));
  await page.route("**/api/events**", (route) => route.fulfill({ json: { events: cases, has_more: false } }));
  await page.route("**/api/dashboard**", (route) => route.fulfill({
    json: { ...dashboard, services: cases.map((event) => ({ ...services[0], name: `outcome-${event.id}`, last_event: event })) },
  }));
  await page.reload();
  for (const event of cases) {
    const row = page.locator("#events tr", { hasText: event.message });
    const badge = row.locator(".kind:visible");
    await expect(badge).toHaveText(event.label);
    await expect(badge).toHaveClass(`kind activity-${event.tone}`);
    await expect(row.locator(".event-msg")).toBeVisible();
    await expect(row.locator("td")).toHaveCount(4);
    await expect(row.locator("td").nth(1)).toHaveText("system");
    const activity = page.locator(`#svc-row-outcome-${event.id} .activity-time`);
    await expect(activity).toHaveClass(`activity-time activity-${event.tone}`);
    await expect(activity).toHaveAttribute("aria-label", new RegExp(event.label));
    if (event.kind === "recovered") {
      await expect(row.locator(".event-detail")).toHaveText(`Rule condition cleared: ${event.rule} · Previous incident severity: ${event.severity}`);
      await expect(row.locator(".event-detail")).toHaveClass("muted event-detail");
      await expect(row).not.toContainText("Restart completed");
      await expect(row.locator(".sev")).toHaveCount(0);
    }
  }
});

test("compact event views keep recovery context and diagnostics visible", async ({ page }) => {
  await page.clock.setFixedTime(new Date("2026-07-20T12:00:00Z"));
  const recovery = {
    id: 101, time: "2026-07-20T11:58:00Z", kind: "recovered", severity: "critical",
    rule: "restart-on-change-version", action: "restart", message: "rule condition recovered",
  };
  const blocked = {
    id: 102, time: recovery.time, kind: "suppressed", action: "restart", status: "blocked",
    message: "guard maintenance-window: package update is running",
  };
  const diagnostic = "long diagnostic: " + "check details; ".repeat(20) + "final diagnostic";
  await page.route("**/api/events**", (route) => route.fulfill({ json: {
    events: [{ ...recovery, watch: "process-queue" }, { ...blocked, watch: "process-queue" },
      { id: 103, time: recovery.time, watch: "process-queue", kind: "error", message: diagnostic }],
    has_more: false,
  } }));
  await page.route("**/api/services/web/events**", (route) => route.fulfill({ json: [recovery, blocked] }));
  await page.route("**/api/applications/nginx/events**", (route) => route.fulfill({ json: [recovery, blocked] }));
  await page.route("**/api/watches", (route) => route.fulfill({ json: watches.map((w) => w.name === "process-queue"
    ? { ...w, last_activity: recovery.time, last_activity_kind: recovery.kind, last_activity_severity: recovery.severity } : w) }));
  await page.route("**/api/applications", (route) => route.fulfill({ json: applications.map((a) => a.name === "nginx"
    ? { ...a, last_event: recovery } : a) }));
  await page.reload();
  for (const selector of ["#svc-row-web", "#wat-row-process-queue", "#app-row-nginx"]) {
    await page.locator(`${selector} .row-toggle`).click();
  }
  for (const caption of ["Recent service events", "Recent watch activity", "Recent application events"]) {
    const table = page.getByRole("table", { name: caption, exact: true });
    const row = table.locator("tbody tr", { hasText: recovery.message });
    await expect(row.locator(".kind:visible")).toHaveText("Recovered");
    await expect(row.locator(".kind:visible")).toHaveClass("kind activity-ok");
    await expect(row.locator(".event-detail")).toHaveText("Rule condition cleared: restart-on-change-version · Previous incident severity: critical");
    await expect(row.locator(".event-msg")).toBeVisible();
    const blockedRow = table.locator("tbody tr", { hasText: blocked.message });
    await expect(blockedRow.locator(".kind:visible")).toHaveText("Restart blocked");
    await expect(blockedRow.locator(".event-msg")).toBeVisible();
  }
  for (const selector of ["#wat-row-process-queue", "#app-row-nginx"]) {
    const activity = page.locator(`${selector} .activity-time`);
    await expect(activity).toHaveClass("activity-time activity-ok");
    await expect(activity).toHaveAttribute("aria-label", /Recovered.*Previous incident severity: critical/);
  }
  const watchTable = page.getByRole("table", { name: "Recent watch activity", exact: true });
  await watchTable.getByRole("button", { name: "Show full event message" }).click();
  await expect(watchTable.locator(".event-msg", { hasText: "long diagnostic" })).toContainText(diagnostic);
});

test("an empty event log names a narrowed view and stays quiet otherwise", async ({ page }) => {
  await page.route("**/api/events**", (route) => route.fulfill({
    json: { events: [], has_more: false },
  }));
  await page.locator("#refresh-now").click();
  const body = page.locator("#events");
  await expect(body).toHaveText("No events yet.");
  await expect(body.locator("td")).toHaveAttribute("colspan", "4");

  // "any time" is still the whole log. A shorter window is a view.
  await page.locator("#event-range").selectOption("all");
  await expect(body).toHaveText("No events yet.");
  await page.locator("#event-range").selectOption("1h");
  await expect(body).toHaveText("No events in this view.");
  await page.locator("#event-range").selectOption("24h");
  await expect(body).toHaveText("No events yet.");

  await page.locator("#event-errors").check();
  await expect(body).toHaveText("No events in this view.");
  await page.locator("#event-errors").uncheck();
  await page.locator("#event-group").check();
  await expect(body).toHaveText("No events yet.");
});

test("the event filters reach any start date and every action a watch takes", async ({ page }) => {
  await page.locator("#event-more-controls > summary").click();
  const eventQuery = async (change) => {
    const request = page.waitForRequest((req) => new URL(req.url()).pathname === "/api/events");
    await change();
    return new URL((await request).url()).searchParams;
  };
  for (const kind of ["remount-failed", "drain_output-skipped"]) {
    expect((await eventQuery(() => page.locator("#event-kind").selectOption(kind))).get("kind")).toBe(kind);
  }
  expect((await eventQuery(() => page.locator("#event-status").selectOption("skipped"))).get("status")).toBe("skipped");

  // A start before the window on the left goes back past it.
  const start = await page.evaluate(() => {
    const day = 24 * 60 * 60 * 1000;
    return new Date(Date.now() - 4 * day - new Date().getTimezoneOffset() * 60 * 1000).toISOString().slice(0, 16);
  });
  const since = (await eventQuery(() => page.locator("#event-from").fill(start))).get("since");
  expect(Number.parseInt(since, 10)).toBeGreaterThanOrEqual(4 * 24 * 60 * 60);
});

test("a slow answer to an earlier event filter does not replace the current one", async ({ page }) => {
  const event = (id, message) => ({ id, time: "2026-07-12T12:00:00Z", watch: "disk", kind: "action", action: "refresh", status: "ok", message });
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route("**/api/events**", async (route) => {
    const errorsOnly = new URL(route.request().url()).searchParams.has("only_errors");
    if (errorsOnly) await held;
    await route.fulfill({ json: { events: [errorsOnly ? event(1, "errors view") : event(2, "full view")], has_more: false } });
  });
  const body = page.locator("#events");
  const slow = page.waitForResponse((response) => response.url().includes("only_errors"));
  await page.locator("#event-errors").check();
  await page.locator("#event-errors").uncheck();
  await expect(body).toContainText("full view");
  release();
  await (await slow).finished();
  await page.evaluate(() => new Promise((resolve) => { requestAnimationFrame(() => requestAnimationFrame(resolve)); }));
  await expect(body).toContainText("full view");
  await expect(body).not.toContainText("errors view");
});

test("clearing the event filters returns to the default window", async ({ page }) => {
  const eventsRequest = () => page.waitForRequest((req) => new URL(req.url()).pathname === "/api/events");
  const since = async (request) => new URL((await request).url()).searchParams.get("since");
  // The request of the first choice has to leave before the next one is awaited,
  // or it is taken for the answer to Escape.
  const filtered = eventsRequest();
  await page.locator("#event-range").selectOption("1h");
  expect(await since(filtered)).toBe("1h");
  const cleared = eventsRequest();
  await page.locator("#event-range").press("Escape");
  expect(await since(cleared)).toBe("24h");
  await expect(page.locator("#event-range")).toHaveValue("24h");
});

test("a refresh keeps the older event pages until the filter changes", async ({ page }) => {
  const event = (id) => ({ id, time: "2026-07-12T12:00:00Z", watch: `w${id}`, kind: "action", action: `a${id}`, status: "ok", message: `event-${id}` });
  let newest = 6;
  const cursors = [];
  await page.route("**/api/events?**", (route) => {
    const before = Number(new URL(route.request().url()).searchParams.get("before_id")) || 0;
    if (before) cursors.push(before);
    const top = before ? before - 1 : newest;
    const ids = [top, top - 1].filter((id) => id > 0);
    return route.fulfill({ json: { events: ids.map(event), has_more: top > 2, next_before_id: top - 1 } });
  });
  const body = page.locator("#events");
  await refreshDashboard(page);
  await expect(body).toContainText("event-5");
  await page.locator("#event-more").click();
  await expect(body).toContainText("event-3");

  newest = 7;
  await refreshDashboard(page);
  await expect(body).toContainText("event-7");
  await expect(body).toContainText("event-3");
  await page.locator("#event-more").click();
  await expect(body).toContainText("event-1");
  expect(cursors).toEqual([5, 3]);

  // A page with nothing in common would leave a gap, so it starts over.
  newest = 20;
  await refreshDashboard(page);
  await expect(body).toContainText("event-20");
  await expect(body).not.toContainText("event-7");

  await page.locator("#event-more").click();
  await expect(body).toContainText("event-17");
  await page.locator("#event-errors").check();
  await expect(body).not.toContainText("event-17");
  await expect(body).toContainText("event-20");
});

test("event clear requires a confirmed count and accepts zero", async ({ page }) => {
  await page.locator("#event-more-controls > summary").click();
  for (const [json, expected] of [
    [{ ok: true }, "events clear: invalid clear confirmation"],
    [{ pruned: 1 }, "events clear: invalid clear confirmation"],
    [{ ok: true, pruned: -1 }, "events clear: invalid clear confirmation"],
    [{ ok: true, pruned: 0 }, "no events to clear"],
  ]) {
    await page.route("**/api/events/clear**", (route) => route.fulfill({ json }), { times: 1 });
    await page.locator("#event-clear").click();
    await page.locator('[data-simple-result="true"]').click();
    await expect(page.locator("#err")).toContainText(expected);
  }
});

test("state compaction requires a confirmed count", async ({ page }) => {
  await page.route("**/api/state/compact**", (route) => route.fulfill({ json: { ok: true } }));
  await page.locator("#menu-toggle").click();
  await page.locator("#state-compact-btn").click();
  await page.locator('[data-simple-result="true"]').click();
  await expect(page.locator("#err")).toContainText("state compact: invalid compact confirmation");
});

for (const { name, compact, result, status } of [
  { name: "clear drops older event pages", result: { ok: true, pruned: 1 }, status: "cleared 1 event" },
  { name: "compact drops older event pages", compact: true, result: { ok: true, pruned: 3, events: 1 }, status: "compacted state: pruned 3 rows" },
  { name: "archive-only compact keeps older event pages", compact: true, result: { ok: true, pruned: 2 }, status: "compacted state: pruned 2 rows" },
]) {
  test(name, async ({ page }) => {
    let ids = [4, 3, 2, 1];
    await page.route("**/api/events?**", (route) => {
      const cursor = Number(new URL(route.request().url()).searchParams.get("before_id")) || Infinity;
      const left = ids.filter((id) => id < cursor);
      const events = left.slice(0, 2).map((id) => ({ id, time: new Date().toISOString(), watch: `w${id}`, kind: "action", action: `a${id}`, status: "ok", message: `event-${id}` }));
      return route.fulfill({ json: { events, has_more: left.length > 2, next_before_id: left[1] || 0 } });
    });
    await page.route(compact ? "**/api/state/compact**" : "**/api/events/clear**", (route) => {
      ids = !compact || result.events ? [4, 3, 2] : [5, 4, 3, 2, 1];
      return route.fulfill({ json: result });
    });
    const body = page.locator("#events");
    await refreshDashboard(page);
    await page.locator("#event-more").click();
    await expect(body).toContainText("event-1");
    await page.locator(compact ? "#menu-toggle" : "#event-more-controls > summary").click();
    await page.locator(compact ? "#state-compact-btn" : "#event-clear").click();
    await page.locator('[data-simple-result="true"]').click();
    await expect(page.locator("#err")).toContainText(status);
    if (compact && !result.events) {
      await expect(body).toContainText("event-5");
      await expect(body).toContainText("event-1");
    } else {
      await expect(body).not.toContainText("event-1");
    }
    await expect(body).toContainText("event-3");
  });
}

test("a late event page cannot restore rows after a clear", async ({ page }) => {
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  let cleared = false;
  await page.route("**/api/events?**", async (route) => {
    const older = new URL(route.request().url()).searchParams.has("before_id");
    const ids = older ? [1] : cleared ? [4, 3] : [3, 2];
    if (older) await held;
    const events = ids.map((id) => ({ id, time: new Date().toISOString(), watch: "disk", kind: "action", message: `event-${id}` }));
    await route.fulfill({ json: { events, has_more: !older, next_before_id: ids.at(-1) } });
  });
  await page.route("**/api/events/clear**", (route) => {
    cleared = true;
    return route.fulfill({ json: { ok: true, pruned: 1 } });
  });
  await refreshDashboard(page);
  const body = page.locator("#events");
  await expect(body).toContainText("event-3");
  const pending = page.waitForRequest((req) => req.url().includes("before_id=2"));
  await page.locator("#event-more").click();
  await pending;
  await page.locator("#event-more-controls > summary").click();
  await page.locator("#event-clear").click();
  await page.locator('[data-simple-result="true"]').click();
  await expect(body).toContainText("event-4");
  release();
  await expect(page.locator("#event-more")).toBeEnabled();
  await expect(body).not.toContainText("event-1");
});

for (const notify of [true, false]) {
  test(`a hidden tab ${notify ? "keeps refreshing to send browser notifications" : "without browser notifications stays quiet"}`, async ({ page }) => {
    await page.addInitScript((enabled) => {
      window.notes = [];
      window.Notification = class extends EventTarget {
        static permission = "granted";

        constructor(title, options) {
          super();
          window.notes.push(`${title}: ${options.body}`);
        }
      };
      let hidden = false;
      Object.defineProperty(Document.prototype, "hidden", { configurable: true, get: () => hidden });
      window.hideTab = () => {
        hidden = true;
        document.dispatchEvent(new Event("visibilitychange"));
      };
      localStorage.setItem("sermo-browser-notify", enabled ? "1" : "0");
      localStorage.setItem("sermo-refresh", "300");
    }, notify);
    let failing = false;
    let polls = 0;
    await page.route("**/api/dashboard**", (route) => {
      polls++;
      return route.fulfill({ json: { ...dashboard, services: services.map((service) => (failing && service.name === "db" ? { ...service, state: "failed" } : service)) } });
    });
    await page.reload();
    await expect(page.locator("#library-row-openssl")).toBeVisible();
    await page.evaluate(() => window.hideTab());
    failing = true;
    if (notify) {
      await expect.poll(() => page.evaluate(() => window.notes)).toEqual(["Sermo: 1 target failing: db"]);
      return;
    }
    // A poll already on its way when the tab was hidden may still land.
    await delay(500);
    polls = 0;
    await delay(1000);
    expect(polls).toBe(0);
    expect(await page.evaluate(() => window.notes)).toEqual([]);
  });
}

test("the change stream reconnects after an HTTP error closed it", async ({ page }) => {
  let connections = 0;
  await page.route("**/api/stream", (route) => {
    connections++;
    return connections === 1
      ? route.fulfill({ status: 502, body: "bad gateway" })
      : route.fulfill({ contentType: "text/event-stream", body: "retry: 600000\n\n" });
  });
  await page.clock.install();
  const refused = page.waitForResponse((response) => response.url().endsWith("/api/stream"));
  await page.reload();
  await refused;
  await expect(page.locator("#svc-row-web")).toBeVisible();
  expect(connections).toBe(1);
  const again = page.waitForResponse((response) => response.url().endsWith("/api/stream"));
  await page.clock.fastForward(5000);
  expect((await again).status()).toBe(200);
});

test("closing an expansion clears a fragment the address bar encoded", async ({ page }) => {
  const name = "disk 50% full";
  await page.route("**/api/watches", (route) => route.fulfill({ json: [{
    name, display_name: "Half disk", check_type: "storage", enabled: true, monitored: true, state: "ok", summary: "Space 50%",
  }] }));
  await refreshDashboard(page);
  const row = page.locator("#watches-section tr", { hasText: "Half disk" }).first();
  const toggle = row.locator(".row-toggle");
  await toggle.click();
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await expect(page).toHaveURL(/#wat:disk%2050%25%20full$/);
  await refreshDashboard(page);
  await expect(toggle).toHaveAttribute("aria-expanded", "true");
  await toggle.click();
  await expect(page).not.toHaveURL(/#/);
  await refreshDashboard(page);
  await expect(toggle).toHaveAttribute("aria-expanded", "false");
});

test("a fragment with a stray percent sign does not break the dashboard", async ({ page }) => {
  await page.goto("/#wat:50%");
  await page.reload();
  await expect(page.locator("#svc-row-web")).toBeVisible();
  await expect(page.locator("#err")).toBeEmpty();
});

test("a date bound that hides every loaded event says the view is empty", async ({ page }) => {
  await page.locator("#event-more-controls > summary").click();
  await page.locator("#event-from").fill("2026-11-01T00:00");
  const body = page.locator("#events");
  await expect(body).toHaveText("No events in this view.");
  await expect(body.locator("td")).toHaveAttribute("colspan", "4");
  await expect(body).not.toContainText("No events match the filter.");
});

test("activity, checks and events share compact ages and keep the full instant on hover", async ({ page }) => {
  const now = new Date("2026-07-20T12:00:00Z");
  await page.clock.setFixedTime(now);
  const ages = [
    { seconds: 0, want: "0s" },
    { seconds: 299, want: "4m 59s" },
    { seconds: 300, want: "5m" },
    { seconds: 301, want: "5m" },
    { seconds: 359, want: "5m" },
    { seconds: 360, want: "6m" },
    { seconds: 7385, want: "2h 3m" },
    { seconds: 86461, want: "1d 1m" },
    { seconds: 15 * 86400, want: "15d" },
    { seconds: 15 * 86400 + 1, want: "15d", hidden: true },
  ].map((age, i) => ({ ...age, name: `age-${i}`, time: new Date(now - age.seconds * 1000).toISOString() }));
  await page.route("**/api/dashboard**", (route) => route.fulfill({
    json: {
      ...dashboard,
      services: ages.map((age) => ({
        ...services[0], name: age.name, display_name: age.name,
        last_event: { time: age.time, kind: "reload" },
      })),
    },
  }));
  await page.route("**/api/watches", (route) => route.fulfill({
    json: ages.map((age) => ({
      ...watches.find((w) => w.name === "process-queue"),
      name: age.name, display_name: age.name,
      last_checked_at: age.time, last_activity: age.time, last_activity_kind: "reload",
    })),
  }));
  await page.route("**/api/applications", (route) => route.fulfill({
    json: ages.map((age) => ({
      ...applications[0], name: age.name, display_name: age.name,
      last_event: { time: age.time, kind: "reload" },
    })),
  }));
  await page.route("**/api/events**", (route) => route.fulfill({
    json: {
      events: ages.map((age, i) => ({ id: i + 1, time: age.time, service: age.name, kind: "action", status: "ok", message: age.name })),
      has_more: false,
    },
  }));
  await page.reload();
  for (const age of ages) {
    const watchCells = page.locator(`#wat-row-${age.name} > td`);
    await expect(watchCells.nth(-4).locator(".activity-time")).toHaveText(age.want);
    const activityCells = [
      page.locator(`#svc-row-${age.name} [data-col="last"]`),
      page.locator(`#app-row-${age.name} [data-col="last"]`),
      watchCells.nth(-3),
    ];
    for (const cell of activityCells) {
      await expect(cell).toHaveText(age.hidden ? "—" : age.want);
      if (!age.hidden) {
        await expect(cell.locator(".event-cell")).toHaveAttribute("title", /UTC · .+ local/);
        await expect(cell.locator(".activity-time")).toHaveAttribute("aria-label", /UTC · Reload/);
      }
    }
    const event = page.locator("#events tr", { hasText: age.name }).locator("td.t span");
    await expect(event).toHaveText(age.want);
    await expect(event).toHaveAttribute("title", /UTC · .+ local/);
  }
  await page.clock.setFixedTime(new Date(now.getTime() + 2000));
  for (const prefix of ["svc", "app"]) {
    await expect(page.locator(`#${prefix}-row-age-1 [data-col="last"]`)).toHaveText("5m");
    await expect(page.locator(`#${prefix}-row-age-8 [data-col="last"]`)).toHaveText("—");
  }
  const watchCells = page.locator("#wat-row-age-8 > td");
  await expect(watchCells.nth(-4).locator(".activity-time")).toHaveText("15d");
  await expect(watchCells.nth(-3)).toHaveText("—");
  await expect(page.locator("#events tr", { hasText: "age-1" }).locator("td.t span")).toHaveText("5m");
  await expect(page.locator("#events tr", { hasText: "age-8" }).locator("td.t span")).toHaveText("15d");
});

test("notifiers show the lowest severity they receive", async ({ page }) => {
  const ops = page.locator("#notifier-rows tr", { hasText: "ops" });
  await expect(ops.locator(".sev-warning")).toHaveText("≥ warning");
  // debug filters nothing.
  await expect(page.locator("#notifier-rows tr", { hasText: "everything" })).toContainText("all");
});

function connectionCheck(name, values = {}, extra = {}) {
  const fields = { host: "127.0.0.1", port: "6379", protocol: "redis", version: "6.3.4", latency_ms: "1 ms", connected_clients: "12 connections", ...values };
  return {
    name, type: "redis", ok: true, ran: true, at: "2026-07-10T12:00:00Z",
    summary: "Probe succeeded", message: `redis ${fields.host}:${fields.port} ok (${fields.version})`,
    readings: Object.entries(fields).filter(([, value]) => value !== null).map(([field, value]) => ({ field, label: field, value })),
    ...extra,
  };
}

async function showConnectionChecks(page, checks) {
  const detail = { ...serviceDetail("web"), checks };
  await page.route("**/api/services/web", (route) => route.fulfill({ json: detail }));
  await page.locator("#svc-row-web .row-toggle").click();
  await expect(page.locator('[data-service-detail="web"]')).toBeVisible();
  return detail;
}

test("service connections summarize targets and a real sample before graphs", async ({ page }) => {
  const checks = [
    connectionCheck("z-health"),
    connectionCheck("a-health", { connected_clients: "15 connections" }),
    connectionCheck("older", { connected_clients: "99 connections" }, { at: "2026-07-10T11:59:00Z" }),
    connectionCheck("other-port", { port: "6380", connected_clients: "0 connections" }),
    connectionCheck("unix", { host: null, port: null, socket: "/run/cache.sock" }),
    connectionCheck("ipv6", { host: "::1" }),
    connectionCheck("stale", { port: "9999" }, { stale: true, ran: false }),
    connectionCheck("skipped", { port: "9998" }, { skipped: true }),
  ];
  const response = await showConnectionChecks(page, checks);
  const detail = page.locator('[data-service-detail="web"]');
  const summary = detail.locator(".service-connections");
  await expect(summary).toBeVisible();
  await expect(summary.locator(".connection-grid")).toHaveCount(4);
  await expect(summary).toContainText("127.0.0.1:6379");
  await expect(summary).toContainText("127.0.0.1:6380");
  await expect(summary).toContainText("[::1]:6379");
  await expect(summary).toContainText("/run/cache.sock");
  await expect(summary).not.toContainText("9999");
  await expect(summary).not.toContainText("9998");
  const first = summary.locator(".connection-grid").first();
  await expect(first).toContainText("a-health");
  await expect(first).toContainText("15");
  await expect(first).not.toContainText("99");
  expect(await summary.evaluate((el) => !!(el.compareDocumentPosition(el.parentElement.querySelector(".metric-grid")) & Node.DOCUMENT_POSITION_FOLLOWING))).toBe(true);
  expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBeLessThanOrEqual(1);
  const results = await new AxeBuilder({ page }).include('[data-service-detail="web"]').withTags(["wcag2a", "wcag2aa", "wcag22aa"]).analyze();
  expect(results.violations.map(({ id, nodes }) => ({ id, targets: nodes.map((n) => n.target) }))).toEqual([]);

  // The choice is stable across ordering changes and follows a newer sample.
  response.checks.reverse();
  await page.locator("#refresh-now").click();
  await expect(summary.locator(".connection-grid").filter({ hasText: "127.0.0.1:6379" })).toContainText("a-health");
  response.checks.find((c) => c.name === "z-health").at = "2026-07-10T12:01:00Z";
  await page.locator("#refresh-now").click();
  await expect(summary.locator(".connection-grid").filter({ hasText: "127.0.0.1:6379" })).toContainText("z-health");
});

test("compact service checks omit details and latency but retain diagnostics", async ({ page }) => {
  await page.setViewportSize({ width: 1440, height: 1000 });
  await showConnectionChecks(page, [
    connectionCheck("healthy"),
    connectionCheck("warning", {}, { ok: false, severity: "warning", message: "writes rejected: quota exceeded" }),
    connectionCheck("custom", {}, { summary: undefined, message: "Custom: keep this operator message" }),
    { name: "unknown", type: "command", ok: true, ran: true, message: "unexpected but useful diagnostic" },
    { name: "certificate", type: "cert", ok: true, ran: true, summary: "Valid for 68 days", message: "valid 68 days, issuer Example CA", readings: [{ field: "issuer", value: "Example CA" }] },
    { name: "http", type: "http", ok: true, ran: true, summary: "HTTP 200", message: "status 200", readings: [{ field: "status", value: "200" }, { field: "latency_ms", label: "Latency", value: "2 ms" }] },
    { name: "latency-only", type: "tcp", ok: true, ran: true, readings: [{ field: "latency_ms", label: "Latency", value: "3 ms" }] },
  ]);
  const table = page.locator('[data-service-detail="web"] .detail-checks-table');
  const healthy = table.locator("tr").filter({ has: page.locator("td:first-child", { hasText: /^healthy$/ }) });
  const cell = healthy.locator("td").last();
  await expect(cell).toHaveText("Probe succeeded");
  await expect(table.locator("details")).toHaveCount(0);
  await expect(table).not.toContainText("127.0.0.1");
  await expect(table).not.toContainText("12 connections");
  await expect(table.locator(".check-readings")).not.toContainText(["latency_ms"]);
  await expect(table).not.toContainText("Latency");
  await expect(table.locator("tr").filter({ has: page.locator("td:first-child", { hasText: /^latency-only$/ }) }).locator("td").last()).toHaveText("—");
  await page.locator("#refresh-now").click();
  await expect(cell).toHaveText("Probe succeeded");
  await expect(table.locator("details")).toHaveCount(0);
  expect(await table.innerText()).toContain("writes rejected: quota exceeded");
  expect(await table.innerText()).toContain("Custom: keep this operator message");
  expect(await table.innerText()).toContain("unexpected but useful diagnostic");
  expect(await table.innerText()).toContain("Valid for 68 days");
  expect(await table.innerText()).not.toContain("Example CA");
  expect(await table.innerText()).toContain("HTTP 200");
  expect(await table.innerText()).not.toContain("status 200");
});

test("terminal session checks keep state, diagnostics and graphs without repeating counts", async ({ page }) => {
  const terminal = (name, count) => ({
    name, type: "terminal_sessions", reports: "state", ran: true, ok: count > 0,
    message: `${count} ${name} session(s) for demo`,
    readings: [{ field: "count", label: "Count", value: String(count) }],
    metrics: [{ name: "count", unit: "sessions", value: count }],
  });
  await showConnectionChecks(page, [
    terminal("tmux", 2), terminal("screen", 0),
    { name: "unavailable", type: "terminal_sessions", reports: "state", ran: true, ok: false,
      message: "terminal sessions: timeout", readings: [{ field: "sample_error", label: "Error", value: "timeout" }] },
    { name: "clients", type: "tcp", ran: true, ok: true, metrics: [{ name: "count", unit: "connections", value: 3 }] },
  ]);
  const detail = page.locator('[data-service-detail="web"]');
  const grid = detail.locator(".runtime-grid");
  await expect(grid).toContainText("clients");
  await expect(grid).not.toContainText(/tmux|screen/);
  const rows = detail.locator(".detail-checks-table tbody tr");
  for (const [name, state] of [["tmux", "active"], ["screen", "inactive"]]) {
    const row = rows.filter({ hasText: name });
    await expect(row.locator("td").nth(2)).toHaveText(state);
    await expect(row.locator("td").last()).toHaveText("—");
    await expect(detail.locator(`[data-service-metric-check="${name}"]`)).toHaveCount(1);
  }
  await expect(rows.filter({ hasText: "unavailable" })).toContainText("terminal sessions: timeout");
});

async function showConsecutiveSessionRows(page) {
  const tmux = (service, check, name, pid, identity) => ({
    service, check, multiplexer: "tmux", user: "root", name, pids: [pid], state: "detached", identity, can_close: true,
  });
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: {
    ...dashboard, sessions: {
      sources: [
        { kind: "ssh", service: "web", state: "available" },
        { kind: "tmux", service: "web", check: "tmux-root", user: "root", state: "available" },
        { kind: "tmux", service: "db", check: "tmux-db", user: "root", state: "available" },
      ],
      ssh: [{ service: "web", user: "root", terminal: "pts/4", pid: 504, start_ticks: 104, can_close: true }],
      terminal: [
        tmux("web", "tmux-root", "first", 501, "$1:101"),
        tmux("web", "tmux-root", "second", 502, "$2:102"),
        tmux("db", "tmux-db", "independent", 503, "$3:103"),
      ],
      database: [],
    },
  } }));
  await page.reload();
}

async function confirmSessionButton(page, selector) {
  await page.locator(selector).click();
  await page.locator('[data-simple-result="true"]').click();
}

test("consecutive session actions queue by service while other services remain independent", async ({ page }) => {
  await showConsecutiveSessionRows(page);
  const posts = [];
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route(/\/api\/services\/(web|db)\/(sessions|terminal-sessions)\//, async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const session = url.searchParams.get("session") || url.searchParams.get("terminal");
    posts.push({ target: `${url.pathname} ${session}`, generation: request.headers()["x-sermo-generation"] });
    if (session === "first") await held;
    await route.fulfill({ json: { ok: true, message: "closed selected target" } });
  });
  try {
    await confirmSessionButton(page, '[data-terminal-session="first"]');
    await expect.poll(() => posts.length).toBe(1);
    await confirmSessionButton(page, '[data-terminal-session="second"]');
    const second = page.locator("#session-rows tr", { hasText: "second" });
    await expect(second).toContainText("queued…");
    await expect(second.locator("[data-terminal-session-close]")).toHaveCount(0);
    await confirmSessionButton(page, '[data-ssh-session-pid="504"]');
    await expect(page.locator("#session-rows tr", { hasText: "pts/4" })).toContainText("queued…");
    await confirmSessionButton(page, '[data-terminal-session="independent"]');
    await expect.poll(() => posts.length).toBe(2);
    expect(posts.map((p) => p.target)).toEqual([
      "/api/services/web/terminal-sessions/tmux-root/close first", "/api/services/db/terminal-sessions/tmux-db/close independent",
    ]);
    // A slow operation must not expire its pending rows and expose duplicates.
    await page.clock.install();
    await page.clock.fastForward(121000);
    await page.locator("#refresh-now").click();
    await expect(second).toContainText("queued…");
    expect(posts).toHaveLength(2);
    release();
    await expect.poll(() => posts.length).toBe(4);
    expect(posts.slice(2).map((p) => p.target)).toEqual([
      "/api/services/web/terminal-sessions/tmux-root/close second", "/api/services/web/sessions/504/close pts/4",
    ]);
    expect(posts.every((p) => p.generation === "7")).toBe(true);
    await expect(second).toContainText("closing…");
  } finally { release(); }
});

for (const failure of ["blocked", "network"]) {
  test(`a ${failure} session action keeps its row error and releases the next confirmed action`, async ({ page }) => {
    await showConsecutiveSessionRows(page);
    let release;
    const held = new Promise((resolve) => { release = resolve; });
    const posts = [];
    let firstAttempts = 0;
    await page.route("**/api/services/web/terminal-sessions/**", async (route) => {
      const session = new URL(route.request().url()).searchParams.get("session");
      posts.push(session);
      if (session === "first" && ++firstAttempts === 1) {
        await held;
        if (failure === "network") await route.abort("failed");
        else await route.fulfill({ status: 409, json: { ok: false, message: "operation in progress" } });
        return;
      }
      await route.fulfill({ json: { ok: true, message: "selected session closed" } });
    });
    try {
      await confirmSessionButton(page, '[data-terminal-session="first"]');
      await confirmSessionButton(page, '[data-terminal-session="second"]');
      await expect(page.locator("#session-rows tr", { hasText: "second" })).toContainText("queued…");
      release();
      await expect.poll(() => posts.length).toBe(2);
      await expect(page.locator("#err")).toContainText("selected session closed");
      const first = page.locator("#session-rows tr", { hasText: "first" });
      await expect(first.getByRole("alert")).toContainText(failure === "network" ? "Failed to fetch" : "operation in progress");
      await page.locator("#refresh-now").click();
      await expect(first.getByRole("alert")).toBeVisible();
      await expect(first.getByRole("button")).toBeEnabled();
      expect(await page.evaluate(() => document.documentElement.scrollWidth - innerWidth)).toBeLessThanOrEqual(1);
      await confirmSessionButton(page, '[data-terminal-session="first"]');
      await expect.poll(() => posts.length).toBe(3);
      expect(posts).toEqual(["first", "second", "first"]);
      await expect(page.locator("#session-rows [role=alert]")).toHaveCount(0);
    } finally { release(); }
  });
}


test("SMB workers show clients and resources and close the confirmed whole group", async ({ page }) => {
  const sessions = {
    sources: [{ kind: "smb", service: "web", check: "sessions", state: "available" }],
    smb: [
      { service: "web", check: "sessions", user: "alice, bob", client: "192.0.2.4", pid: 101, start_ticks: 1234,
        session_count: 2, identity: "group:1234", can_close: true, cpu_ready: true, cpu: 2.5, memory_ready: true, rss: 2097152 },
      { service: "web", check: "sessions", user: "<script>unsafe</script>", client: "2001:db8::2", pid: 102,
        session_count: 1, can_close: false, message: "cluster session" },
    ],
  };
  await page.route("**/api/dashboard**", (route) => route.fulfill({ json: { ...dashboard, sessions } }));
  let closeRequest;
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  await page.route("**/api/services/web/smb-sessions/sessions/close**", async (route) => {
    closeRequest = new URL(route.request().url());
    await held;
    await route.fulfill({ json: { ok: true, message: "closed" } });
  });
  await page.locator("#refresh-now").click();
  const row = page.locator("#session-rows tr", { hasText: "192.0.2.4" });
  await expect(row).toContainText("alice, bob");
  await expect(row).toContainText("2 SMB session(s)");
  await expect(row).toContainText("2 MiB");
  await expect(row).toContainText("2.5%");
  const unsafe = page.locator("#session-rows tr", { hasText: "2001:db8::2" });
  await expect(unsafe).toContainText("<script>unsafe</script>");
  await expect(unsafe.locator("script, [data-smb-session-close]")).toHaveCount(0);
  await row.locator("[data-smb-session-close]").click();
  await expect(page.locator("#simple-confirm")).toContainText("all 2 SMB session(s) of alice, bob");
  await expect(page.locator("#simple-confirm")).toContainText("Open files and transfers");
  await page.locator("#simple-confirm-ok").click();
  await expect.poll(() => closeRequest?.searchParams.get("identity")).toBe("group:1234");
  await expect(row.locator(".session-busy")).toContainText("closing");
  release();
  await expect(page.locator("#err")).toContainText("closed");
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow).toBe(0);
  const accessibility = await new AxeBuilder({ page }).include("#sessions-section").withTags(["wcag2a", "wcag2aa", "wcag21aa", "wcag22aa"]).analyze();
  expect(accessibility.violations).toEqual([]);
});
