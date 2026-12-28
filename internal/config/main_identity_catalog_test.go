package config

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"testing"

	"sermo/internal/cfgval"
	"sermo/internal/process"
	"sermo/internal/servicemgr"
)

// A daemon's main identity is where its init system and distribution put it:
// rspamd keeps a root main process under an init script and runs entirely as
// its own user under the packaged systemd unit, and Debian drops rpcbind and
// snmpd to system users. A profile that names one of them blocks every
// operation on the hosts that have the other.
func TestCatalogMainIdentityFollowsInitAndDistribution(t *testing.T) {
	for _, tc := range []struct {
		service, backend, os string
		selector, user, cmd  string
		absent               string
	}{
		{service: "rspamd", backend: string(servicemgr.BackendOpenRC), selector: process.RoleMain, user: "root", absent: "main-systemd"},
		{service: "rspamd", backend: string(servicemgr.BackendSystemd), selector: "main-systemd", user: "rspamd", cmd: "^rspamd: main process", absent: process.RoleMain},
		{service: "rpcbind", backend: string(servicemgr.BackendSystemd), os: "gentoo", selector: process.RoleMain, user: "root"},
		{service: "rpcbind", backend: string(servicemgr.BackendSystemd), os: "debian", selector: process.RoleMain, user: "_rpc"},
		{service: "snmpd", backend: string(servicemgr.BackendSystemd), os: "gentoo", selector: process.RoleMain, user: "root"},
		{service: "snmpd", backend: string(servicemgr.BackendSystemd), os: "debian", selector: process.RoleMain, user: "Debian-snmp"},
		{service: "rpcbind", backend: string(servicemgr.BackendSystemd), os: "ubuntu", selector: process.RoleMain, user: "_rpc"},
		{service: "snmpd", backend: string(servicemgr.BackendSystemd), os: "ubuntu", selector: process.RoleMain, user: "Debian-snmp"},
		{service: "named", backend: string(servicemgr.BackendSystemd), os: "gentoo", selector: process.RoleMain, user: "named"},
		{service: "named", backend: string(servicemgr.BackendSystemd), os: "debian", selector: process.RoleMain, user: "bind"},
		{service: "named", backend: string(servicemgr.BackendSystemd), os: "ubuntu", selector: process.RoleMain, user: "bind"},
		{service: "apache", backend: string(servicemgr.BackendSystemd), os: "debian", selector: "workers", user: "www-data"},
		{service: "apache", backend: string(servicemgr.BackendSystemd), os: "rhel", selector: "workers", user: "apache"},
		{service: "apache", backend: string(servicemgr.BackendSystemd), os: "almalinux", selector: "workers", user: "apache"},
		{service: "apache", backend: string(servicemgr.BackendSystemd), os: "centos", selector: "workers", user: "apache"},
		{service: "apache", backend: string(servicemgr.BackendSystemd), os: "fedora", selector: "workers", user: "apache"},
		{service: "apache", backend: string(servicemgr.BackendSystemd), os: "rocky", selector: "workers", user: "apache"},
	} {
		t.Run(tc.service+"/"+tc.backend+"/"+tc.os, func(t *testing.T) {
			if tc.os != "" {
				old := detectedOS
				detectedOS = tc.os
				t.Cleanup(func() { detectedOS = old })
			}
			processes := nested(t, resolveCatalogService(t, tc.service, tc.backend).Tree, process.SectionProcesses)
			selector, ok := processes[tc.selector].(map[string]any)
			if !ok {
				t.Fatalf("selectors = %v, want %q", slices.Sorted(maps.Keys(processes)), tc.selector)
			}
			if got := cfgval.String(selector["user"]); got != tc.user {
				t.Fatalf("%s user = %q, want %q", tc.selector, got, tc.user)
			}
			if got := cfgval.String(selector["cmd"]); got != tc.cmd {
				t.Fatalf("%s cmd = %q, want %q", tc.selector, got, tc.cmd)
			}
			if _, present := processes[tc.absent]; tc.absent != "" && present {
				t.Fatalf("selectors = %v, want no %q under %s", slices.Sorted(maps.Keys(processes)), tc.absent, tc.backend)
			}
		})
	}
}

// The init definitions start these scripts from /usr/sbin, and the app's binary
// variable reads /usr/bin where /usr/sbin links to it: a selector built from
// that variable matches no process there.
func TestCatalogScriptSelectorsMatchThePackagedCommandLine(t *testing.T) {
	for service, command := range map[string]string{
		"ksmtuned":  "/usr/bin/bash %sksmtuned",
		"tuned":     "/usr/bin/python3.13 -Es %stuned -l -P",
		"tuned-ppd": "/usr/bin/python3.13 -Es %stuned-ppd -l",
	} {
		main := nested(t, resolveCatalogService(t, service, backendSystemd).Tree, process.SectionProcesses, process.RoleMain)
		pattern, err := regexp.Compile(cfgval.String(main["cmd"]))
		if err != nil {
			t.Fatalf("%s main cmd: %v", service, err)
		}
		for _, dir := range []string{"/usr/sbin/", "/usr/bin/"} {
			if cmdline := fmt.Sprintf(command, dir); !pattern.MatchString(cmdline) {
				t.Errorf("%s main cmd %q does not match %q", service, pattern, cmdline)
			}
		}
		if cmdline := "/usr/bin/python3.13 -Es /usr/sbin/tuned-adm active"; pattern.MatchString(cmdline) {
			t.Errorf("%s main cmd %q matches %q", service, pattern, cmdline)
		}
	}
}
