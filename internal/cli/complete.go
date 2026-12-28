package cli

import (
	_ "embed"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/pflag"

	"sermo/internal/cfgval"
	"sermo/internal/checks"
	"sermo/internal/config"
	"sermo/internal/servicemgr"
	"sermo/internal/webcred"
)

// commandComplete is the hidden command that the completion script runs with
// the words typed so far, the last one being the word to complete. It prints
// the candidates, one per line.
const commandComplete = "__complete"

// Placeholders of commandUsages that stand for a name of the configuration.
const (
	placeholderCommand = "COMMAND"
	placeholderService = "SERVICE"
	placeholderTarget  = "TARGET"
	placeholderName    = "NAME"
	placeholderButton  = "BUTTON"
	placeholderWatch   = "WATCH"
)

// watchPlaceholders are the placeholders that only watches of one check type
// can take.
var watchPlaceholders = map[string]string{
	"UNOWNED_" + placeholderWatch:     checks.CheckTypeUnownedProcesses,
	"RAID_" + placeholderWatch:        checks.CheckTypeRAID,
	"STORAGE_" + placeholderWatch:     checks.CheckTypeStorage,
	"REPLICATION_" + placeholderWatch: checks.CheckTypeReplication,
}

//go:embed sermoctl.bash
var bashCompletion string

func (a App) runCompletion(opts options) int {
	if len(opts.args) != 1 || opts.args[0] != "bash" {
		return a.commandUsageError(commandCompletion, "completion requires the shell bash")
	}
	fmt.Fprint(a.Stdout, bashCompletion)
	return exitSuccess
}

// runComplete never fails: a configuration that this account cannot read only
// takes the names away.
func (a App) runComplete(words []string) int {
	if len(words) == 0 {
		return exitSuccess
	}
	current := words[len(words)-1]
	line := readTypedLine(words[:len(words)-1])
	for _, candidate := range a.candidates(line, current) {
		if strings.HasPrefix(candidate, current) {
			fmt.Fprintln(a.Stdout, candidate)
		}
	}
	return exitSuccess
}

// typedLine is what the words before the one to complete say.
type typedLine struct {
	flags   *pflag.FlagSet
	config  string
	command string
	args    []string
	// pending is the flag whose value is the word to complete.
	pending string
	// wrapped is set after `--`, where the words belong to another command.
	wrapped bool
}

func readTypedLine(words []string) typedLine {
	line := typedLine{flags: newFlagSet(&options{}, new(string), new([]string))}
	for _, word := range words {
		name, value, hasValue := strings.Cut(strings.TrimPrefix(word, "--"), "=")
		switch {
		case line.pending != "":
			line.setValue(line.pending, word)
			line.pending = ""
		case word == "--":
			line.wrapped = true
			return line
		case strings.HasPrefix(word, "--"):
			if hasValue {
				line.setValue(name, value)
			} else if takesValue(line.flags, name) {
				line.pending = name
			}
		case strings.HasPrefix(word, "-"):
		case line.command == "":
			line.command = word
		default:
			line.args = append(line.args, word)
		}
	}
	return line
}

func (l *typedLine) setValue(flag, value string) {
	if flag == cliFlagConfig {
		l.config = value
	}
}

func takesValue(flags *pflag.FlagSet, name string) bool {
	flag := flags.Lookup(name)
	return flag != nil && flag.NoOptDefVal == ""
}

// candidates lists what the word to complete can be, whatever it holds already.
func (a App) candidates(line typedLine, current string) []string {
	if line.wrapped {
		return nil
	}
	if line.pending != "" {
		return a.flagValues(line, line.pending)
	}
	if name, _, ok := strings.Cut(current, "="); ok && strings.HasPrefix(name, "--") {
		values := a.flagValues(line, strings.TrimPrefix(name, "--"))
		for i, value := range values {
			values[i] = name + "=" + value
		}
		return values
	}
	usage, known := lookupCommandUsage(line.command)
	if strings.HasPrefix(current, "-") {
		return append(usageFlags(usage), globalFlags()...)
	}
	if line.command == "" {
		return commandNames()
	}
	if !known {
		return nil
	}
	next := nextArguments(usage, line)
	if len(next) == 0 && current == "" {
		return usageFlags(usage)
	}
	var found []string
	for _, word := range next {
		if isPlaceholder(word) {
			found = append(found, a.placeholderValues(line, word)...)
		} else {
			found = append(found, word)
		}
	}
	slices.Sort(found)
	return slices.Compact(found)
}

func globalFlags() []string {
	names := []string{cliFlagBackend, cliFlagConfig, cliFlagHelp, cliFlagJSON, cliFlagQuiet, cliFlagTimeout, cliFlagVersion}
	for i, name := range names {
		names[i] = "--" + name
	}
	return names
}

func commandNames() []string {
	names := make([]string, 0, len(commandUsages))
	for _, usage := range commandUsages {
		names = append(names, usage.Name)
	}
	return names
}

// usageFlags lists the flags that the help of a command names, in its usage or
// at the start of a line of its flags.
func usageFlags(usage commandUsage) []string {
	var names []string
	add := func(word string) {
		if word = strings.Trim(word, "[]"); strings.HasPrefix(word, "--") && word != "--" {
			names = append(names, word)
		}
	}
	for _, line := range usage.Usage {
		for word := range strings.FieldsSeq(line) {
			add(word)
		}
	}
	for _, line := range usage.Flags {
		name, _, _ := strings.Cut(line, " ")
		add(name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// lineForm is the command of a usage line with its subcommand, when the line
// names one before any argument or flag.
func lineForm(line string) string {
	// The first two words are sermoctl and the command.
	words := strings.Fields(line)[1:]
	if len(words) > 1 && !isPlaceholder(words[1]) && !strings.ContainsAny(words[1][:1], "[-") {
		return words[0] + " " + words[1]
	}
	return words[0]
}

// form is the command followed by its first argument when the usage names that
// argument as a subcommand, and the command alone otherwise.
func (u commandUsage) form(argument string) string {
	form := u.Name + " " + argument
	if slices.ContainsFunc(u.Usage, func(line string) bool { return lineForm(line) == form }) {
		return form
	}
	return u.Name
}

// formsWithFlag lists the forms of the commands that take flag: the ones whose
// usage line names it, or every form of a command that names it only among its
// flags.
func formsWithFlag(usages []commandUsage, flag string) []string {
	var forms []string
	for _, usage := range usages {
		if !slices.Contains(usageFlags(usage), flag) {
			continue
		}
		lines := slices.DeleteFunc(slices.Clone(usage.Usage), func(line string) bool {
			return !slices.Contains(usageFlags(commandUsage{Usage: []string{line}}), flag)
		})
		if len(lines) == 0 {
			lines = usage.Usage
		}
		for _, line := range lines {
			forms = append(forms, lineForm(line))
		}
	}
	return slices.Compact(forms)
}

// usageWord is a positional word of a usage line: the choices that `|`
// separates, each one a literal or a placeholder in capitals.
type usageWord struct {
	choices  []string
	optional bool
	repeats  bool
}

func isPlaceholder(word string) bool {
	return word == strings.ToUpper(word)
}

func (w usageWord) accepts(typed string) bool {
	return slices.ContainsFunc(w.choices, func(choice string) bool {
		return choice == typed || isPlaceholder(choice)
	})
}

// nextArguments returns the literals and the placeholders that some usage line
// of the command allows after the arguments typed.
func nextArguments(usage commandUsage, line typedLine) []string {
	var next []string
	for _, text := range usage.Usage {
		// The first two words are sermoctl and the command.
		if words := strings.Fields(text); len(words) > 1 && words[1] == usage.Name {
			next = append(next, nextWords(positionalWords(words[2:], line.flags), line.args)...)
		}
	}
	slices.Sort(next)
	return slices.Compact(next)
}

// positionalWords leaves out of a usage line its flags with their values, and
// what follows `--`.
func positionalWords(words []string, flags *pflag.FlagSet) []usageWord {
	var pattern []usageWord
	isValue := false
	for _, word := range words {
		bare := strings.Trim(word, "[]")
		switch {
		case bare == "--":
			return pattern
		case isValue:
			isValue = false
		case strings.HasPrefix(bare, "-"):
			isValue = takesValue(flags, strings.TrimPrefix(bare, "--"))
		default:
			choices, repeats := strings.CutSuffix(bare, "...")
			pattern = append(pattern, usageWord{
				choices: strings.Split(choices, "|"), optional: strings.HasPrefix(word, "["), repeats: repeats,
			})
		}
	}
	return pattern
}

func nextWords(pattern []usageWord, typed []string) []string {
	if len(pattern) == 0 {
		return nil
	}
	var next []string
	word, rest := pattern[0], pattern[1:]
	if word.optional {
		next = nextWords(rest, typed)
	}
	if len(typed) == 0 {
		return append(next, word.choices...)
	}
	if word.accepts(typed[0]) {
		next = append(next, nextWords(rest, typed[1:])...)
		if word.repeats {
			next = append(next, nextWords(pattern, typed[1:])...)
		}
	}
	return next
}

func (a App) flagValues(line typedLine, flag string) []string {
	switch flag {
	case cliFlagBackend:
		return []string{string(servicemgr.BackendAuto), string(servicemgr.BackendSystemd), string(servicemgr.BackendOpenRC)}
	case cliFlagHash:
		return webcred.Formats()
	case cliFlagNotify:
		return append(a.notifierNames(line), commandArgAll)
	default:
		return nil
	}
}

// placeholderValues lists the names that the configuration gives a placeholder
// of the command typed.
func (a App) placeholderValues(line typedLine, placeholder string) []string {
	if placeholder == placeholderCommand {
		return commandNames()
	}
	if line.command == commandNotifier && placeholder == placeholderName {
		return a.notifierNames(line)
	}
	cfg := a.completionConfig(line)
	if cfg == nil {
		return nil
	}
	if checkType, ok := watchPlaceholders[placeholder]; ok {
		return watchNames(cfg, checkType)
	}
	switch placeholder {
	case placeholderService:
		return cfg.SortedServiceNames()
	case placeholderTarget:
		if line.command == commandSLA {
			return append(cfg.SortedServiceNames(), cfg.AvailabilityWatchNames()...)
		}
		return mountNames(cfg)
	case placeholderWatch:
		if line.command == commandSessions {
			return serviceEntryNames(cfg, line.args[1], config.SectionWatches, checks.CheckTypeDBQueries)
		}
		return watchNames(cfg, "")
	case placeholderButton:
		return serviceEntryNames(cfg, line.args[0], config.SectionButtons, "")
	default:
		return nil
	}
}

func (a App) completionConfig(line typedLine) *config.Config {
	cfg, err := a.LoadConfig(options{config: line.config}.globalPath())
	if err != nil {
		return nil
	}
	return cfg
}

func (a App) notifierNames(line typedLine) []string {
	cfg := a.completionConfig(line)
	return slices.Sorted(maps.Keys(cfg.Notifiers()))
}

func mountNames(cfg *config.Config) []string {
	mounts, _ := cfg.StorageMounts()
	names := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		names = append(names, mount.Name)
	}
	return names
}

// watchNames lists the host watches and the service watches, "<service>:<watch>",
// whose check is of checkType, or all of them when it is empty.
func watchNames(cfg *config.Config, checkType string) []string {
	hostWatches, _ := cfg.ResolveWatches()
	names := entryNames(hostWatches, checkType)
	for _, service := range cfg.SortedServiceNames() {
		for _, watch := range serviceEntryNames(cfg, service, config.SectionWatches, checkType) {
			names = append(names, service+":"+watch)
		}
	}
	return names
}

func serviceEntryNames(cfg *config.Config, service, section, checkType string) []string {
	resolved, _ := cfg.Resolve(canonicalServiceIfKnown(cfg, service))
	entries, _ := resolved.Tree[section].(map[string]any)
	return entryNames(entries, checkType)
}

func entryNames(entries map[string]any, checkType string) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(entries)) {
		entry, _ := entries[name].(map[string]any)
		check, _ := entry[config.WatchKeyCheck].(map[string]any)
		if checkType == "" || cfgval.String(check[checks.CheckKeyType]) == checkType {
			names = append(names, name)
		}
	}
	return names
}
