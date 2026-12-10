// Package mcpaccess owns the access levels and the policy of the `mcp` block of
// sermo.yml: what each MCP client may do through sermoctl. It validates and
// reads the block in one place and links no MCP code, so configuration
// validation shares its vocabulary without pulling the SDK into sermod.
package mcpaccess

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"sermo/internal/cfgval"
)

// Level is how much an MCP client may do. The names and their order are those
// of netbrida and glus, so one vocabulary grants access in every tool; each
// level includes the ones before it.
type Level int

const (
	// None offers no tool.
	None Level = iota
	// Read reports state: services, watches, events, availability, locks,
	// notifiers, mounts, inventories and panic mode, with command lines cut to
	// the executable as the dashboard shows them to a guest.
	Read
	// Backup also shows what can carry accounts or secrets: sessions (users,
	// client addresses, SQL text), full command lines and configuration
	// validation, whose issues can quote configured values.
	Backup
	// Write also applies reversible controls that stop no service: monitoring,
	// notification mutes, alarm silences, probes, preflight checks, refreshes,
	// notifier tests and mount alerts. Probes and preflight run configured
	// commands.
	Write
	// Admin also runs operations that change or interrupt service: lifecycle
	// actions, session closes and statement kills, expansion, mounts, buttons,
	// panic mode, lock release and daemon reload.
	Admin
)

// Keys of the `mcp` block.
const (
	KeyAccess    = "access"
	KeyClients   = "clients"
	KeyRedact    = "redact"
	KeyMaxOutput = "max_output"
)

// The output bound applies to stdout and stderr each, before redaction.
const (
	DefaultMaxOutput = 256 << 10
	minMaxOutput     = 16 << 10
	maxMaxOutput     = 4 << 20
	// maxClientName keeps a client name readable in an audit line.
	maxClientName = 64
)

// Names lists the levels in order.
func Names() []string { return []string{"none", "read", "backup", "write", "admin"} }

// ParseLevel reads a level from its name.
func ParseLevel(name string) (Level, bool) {
	index := slices.Index(Names(), name)
	return Level(index), index >= 0
}

func (l Level) String() string {
	if names := Names(); l >= None && int(l) < len(names) {
		return names[l]
	}
	return fmt.Sprintf("level(%d)", int(l))
}

// ValidClientName reports whether name can name a client: lowercase letters,
// digits, dots, dashes and underscores, starting with a letter or digit. The
// name reaches the audit line and a forced SSH command unquoted.
func ValidClientName(name string) bool {
	if name == "" || len(name) > maxClientName {
		return false
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case i > 0 && (r == '.' || r == '-' || r == '_'):
		default:
			return false
		}
	}
	return true
}

// Policy is the resolved `mcp` block.
type Policy struct {
	// Clients are the clients `sermoctl mcp --client NAME` selects, each with
	// its own level, which replaces Access.
	Clients map[string]Level
	// Redact lists exact strings replaced in every result.
	Redact []string
	// Access is the level of a server started without --client.
	Access Level
	// MaxOutput bounds stdout and stderr of one command, in bytes.
	MaxOutput int
}

// Level is the access of client, or of the policy for no client. A client the
// policy does not name gets none, so removing it revokes its next request.
func (p Policy) Level(client string) Level {
	if client == "" {
		return p.Access
	}
	level, found := p.Clients[client]
	if !found {
		return None
	}
	return level
}

// Names reports whether the policy defines the client called name.
func (p Policy) Names(name string) bool {
	_, found := p.Clients[name]
	return found
}

// FromConfig reads a block Check accepted. Without the block MCP offers
// nothing: Sermo can restart services, so access is granted explicitly.
func FromConfig(raw any) Policy {
	policy := Policy{Access: None, MaxOutput: DefaultMaxOutput}
	block, ok := raw.(map[string]any)
	if !ok {
		return policy
	}
	if level, ok := ParseLevel(cfgval.String(block[KeyAccess])); ok {
		policy.Access = level
	}
	if clients, ok := block[KeyClients].(map[string]any); ok {
		policy.Clients = make(map[string]Level, len(clients))
		for name, value := range clients {
			entry, _ := value.(map[string]any)
			if level, ok := ParseLevel(cfgval.String(entry[KeyAccess])); ok {
				policy.Clients[name] = level
			}
		}
	}
	policy.Redact, _ = cfgval.StrictStringArray(block[KeyRedact])
	if size, ok := cfgval.ByteSize(block[KeyMaxOutput]); ok && size > 0 {
		policy.MaxOutput = int(min(size, maxMaxOutput))
	}
	return policy
}

// Check validates the block and returns one message per problem, each naming
// its field under prefix.
func Check(prefix string, raw any) []string {
	block, ok := raw.(map[string]any)
	if !ok {
		return []string{prefix + " must be a mapping"}
	}
	var issues []string
	for _, key := range slices.Sorted(maps.Keys(block)) {
		switch key {
		case KeyAccess, KeyClients, KeyRedact, KeyMaxOutput:
		default:
			issues = append(issues, fmt.Sprintf("%s.%s is not supported", prefix, key))
		}
	}
	if value, present := block[KeyAccess]; present {
		issues = append(issues, checkLevel(prefix+"."+KeyAccess, value)...)
	}
	if value, present := block[KeyClients]; present {
		issues = append(issues, checkClients(prefix+"."+KeyClients, value)...)
	}
	if value, present := block[KeyRedact]; present {
		list, err := cfgval.StrictStringArray(value)
		if err != nil || slices.Contains(list, "") {
			issues = append(issues, prefix+"."+KeyRedact+" must be a list of non-empty strings")
		}
	}
	if value, present := block[KeyMaxOutput]; present {
		size, ok := cfgval.ByteSize(value)
		if !ok || size < minMaxOutput || size > maxMaxOutput {
			issues = append(issues, fmt.Sprintf("%s.%s %q must be a size from 16K to 4M", prefix, KeyMaxOutput, cfgval.String(value)))
		}
	}
	return issues
}

func checkLevel(field string, value any) []string {
	if _, ok := ParseLevel(cfgval.String(value)); !ok {
		return []string{fmt.Sprintf("%s %q must be one of %s", field, cfgval.String(value), strings.Join(Names(), ", "))}
	}
	return nil
}

func checkClients(field string, value any) []string {
	clients, ok := value.(map[string]any)
	if !ok {
		return []string{field + " must be a mapping of client names"}
	}
	var issues []string
	for _, name := range slices.Sorted(maps.Keys(clients)) {
		entryField := field + "." + name
		if !ValidClientName(name) {
			issues = append(issues, entryField+": a client name uses lowercase letters, digits, dots, dashes and underscores, up to 64")
			continue
		}
		entry, ok := clients[name].(map[string]any)
		if !ok {
			issues = append(issues, entryField+" must be a mapping")
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(entry)) {
			if key != KeyAccess {
				issues = append(issues, fmt.Sprintf("%s.%s is not supported", entryField, key))
			}
		}
		// A client without its own level would get the policy's, which is not
		// what naming it reads as.
		level, present := entry[KeyAccess]
		if !present {
			issues = append(issues, entryField+"."+KeyAccess+" is required")
			continue
		}
		issues = append(issues, checkLevel(entryField+"."+KeyAccess, level)...)
	}
	return issues
}
