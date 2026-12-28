package config

import (
	"testing"

	"sermo/internal/cfgval"
)

const mountGlobal = `
engine:
  runtime: /run/sermo
  backend: auto
paths:
  services: [ @ROOT@/services ]
  watches: [ @ROOT@/mounts ]

defaults:
  policy:
    cooldown: 5m
`

func TestLoadMountWatchFromWatchesPath(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": mountGlobal,
		"mounts/backup.yml": `
name: mount-backup
display_name: Backup mount
category: storage
check: { type: storage, path: /mnt/backup, mounted: true }
mount:
  refcount: true
  umount: { term_timeout: 12s, kill_timeout: 5s }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := storageMountNames(cfg); len(got) != 1 || got[0] != "mount-backup" {
		t.Fatalf("mount-backup not loaded: %v", got)
	}
	if got, errs := cfg.StorageNameByPath("/mnt/backup"); got != "mount-backup" || len(errs) != 0 {
		t.Fatalf("StorageNameByPath = %q, %v, want mount-backup and no errors", got, errs)
	}
	if issues := Validate(cfg); len(issues) != 0 {
		t.Fatalf("Validate issues: %v", issues)
	}
}

func TestResolveStoragesReturnsResolvedStorageWatchesInNameOrder(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": mountGlobal + `
  variables:
    mount_root: /mnt
`,
		"mounts/z-data.yml": `
name: z-data
check: { type: storage, path: "${mount_root}/data", mounted: true }
`,
		"mounts/a-backup.yml": `
name: a-backup
display_name: Backup mount
check: { type: storage, path: "${mount_root}/backup", mounted: true }
mount: {}
`,
		"mounts/load.yml": `
name: load
check: { type: load, load5: { op: ">", value: 3 } }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	storages, errs := cfg.ResolveStorages()
	if len(errs) != 0 {
		t.Fatalf("ResolveStorages() errors = %v", errs)
	}
	if len(storages) != 2 {
		t.Fatalf("ResolveStorages() = %+v, want two entries", storages)
	}
	if storages[0].Name != "a-backup" || storages[1].Name != "z-data" {
		t.Fatalf("ResolveStorages() names = %q, %q, want a-backup, z-data", storages[0].Name, storages[1].Name)
	}
	if got := cfgval.String(storages[0].Tree[EntryKeyPath]); got != "/mnt/backup" {
		t.Fatalf("a-backup path = %q, want /mnt/backup", got)
	}
	if _, ok := storages[0].Tree[StorageKeyMount].(map[string]any); !ok {
		t.Fatalf("a-backup tree = %+v, want resolved mount block", storages[0].Tree)
	}
}

// A watch that does not expand must not turn a configured path into an
// unconfigured one: the owner is still found, and an unmatched path carries the
// errors so the caller cannot treat it as ephemeral.
func TestStorageNameByPathReportsWatchesThatDoNotExpand(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": mountGlobal,
		"mounts/backup.yml": `
name: mount-backup
check: { type: storage, path: /mnt/backup, mounted: true }
mount: {}
`,
		"mounts/broken.yml": `
name: broken
check: { type: storage, path: "${missing}/data", mounted: true }
mount: {}
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, errs := cfg.StorageNameByPath("/mnt/backup/"); got != "mount-backup" || len(errs) == 0 {
		t.Fatalf("StorageNameByPath(/mnt/backup/) = %q, %v, want mount-backup with the expansion error", got, errs)
	}
	if got, errs := cfg.StorageNameByPath("/mnt/data"); got != "" || len(errs) == 0 {
		t.Fatalf("StorageNameByPath(/mnt/data) = %q, %v, want no owner and the expansion error", got, errs)
	}
}

func TestMountValidationRejectsRemovedUmountEscalationKeys(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": mountGlobal,
		"mounts/backup.yml": `
name: mount-backup
check: { type: storage, path: /mnt/backup, mounted: true }
mount:
  umount: { allow_sigkill: true, allow_lazy: true }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	issues := Validate(cfg)
	if !hasIssue(issues, `mount.umount key "allow_sigkill" is not one of term_timeout, kill_timeout`) ||
		!hasIssue(issues, `mount.umount key "allow_lazy" is not one of term_timeout, kill_timeout`) {
		t.Fatalf("Validate issues = %v, want removed umount escalation keys rejected", issues)
	}
}

func TestMountValidationRejectsStopPolicyActionPermission(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": mountGlobal,
		"mounts/backup.yml": `
name: mount-backup
check: { type: storage, path: /mnt/backup, mounted: true }
mount:
  stop_policy:
    force_kill: true
    kill_only_if: { users: [root], exe_any: [/usr/bin/rsync], "50%done": 1 }
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	issues := Validate(cfg)
	if !hasIssue(issues, `mount.stop_policy key "force_kill" is not one of kill_only_if`) {
		t.Fatalf("Validate issues = %v, want mount stop_policy force_kill rejected", issues)
	}
	mustHave(t, issues, "mount.stop_policy.kill_only_if.50%done is not supported")
}

func TestMountBlockRequiresStorageWatch(t *testing.T) {
	global := writeConfig(t, map[string]string{
		"sermo.yml": mountGlobal,
		"mounts/web.yml": `
name: web
check: { type: load, load5: { op: ">", value: 3 } }
mount: {}
`,
	})
	cfg, err := loadConfig(t, global)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if issues := Validate(cfg); !hasIssue(issues, "watches.web.mount is only valid on a storage watch") {
		t.Fatalf("Validate issues = %v, want mount/storage-watch error", issues)
	}
}

func storageMountNames(cfg *Config) []string {
	mounts, _ := cfg.StorageMounts()
	names := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		names = append(names, mount.Name)
	}
	return names
}
