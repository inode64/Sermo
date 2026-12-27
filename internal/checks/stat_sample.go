package checks

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"sermo/internal/execx"
)

type statSource struct {
	service string
	binary  string
	runner  execx.Runner
	timeout time.Duration
}

type statSample struct {
	once   sync.Once
	runner execx.Runner
	args   []string
	result execx.Result
	err    error
}

// All filters are known before the batch starts. Only the first check to
// acquire its limiter slot launches the reader. Each check still evaluates
// its own fields, growth window and severity.
func (s *statSample) Run(ctx context.Context, name string, _ ...string) (execx.Result, error) {
	s.once.Do(func() { s.result, s.err = s.runner.Run(ctx, name, s.args...) })
	return s.result, s.err
}

// Share only the catalog's read-only counter shape. A raw output assertion,
// different identity or a custom option needs the exact original invocation.
func (c commandCheck) statSource() (statSource, bool) {
	if len(c.increases) == 0 || len(c.argv) < 5 || c.user != "" || c.ifExists != "" || c.onChange || c.numeric ||
		c.stdout.Active() || c.stderr.Active() || c.version.Active() || c.analyzer.Active() || len(c.exports) > 0 || len(c.expectJSON) > 0 {
		return statSource{}, false
	}
	switch filepath.Base(c.argv[0]) {
	case "varnishstat", "vinylstat":
	default:
		return statSource{}, false
	}
	if c.argv[1] != "-1" || c.argv[2] != "-j" || len(c.argv)%2 != 1 || !reflect.ValueOf(c.runner).Comparable() {
		return statSource{}, false
	}
	for i := 3; i < len(c.argv); i += 2 {
		if c.argv[i] != "-I" || !strings.HasPrefix(c.argv[i+1], "MAIN.") && !strings.HasPrefix(c.argv[i+1], "MGT.") {
			return statSource{}, false
		}
	}
	return statSource{service: c.service, binary: c.argv[0], runner: c.runner, timeout: c.timeout}, true
}

func shareStatSamples(built []Built) []Built {
	var shared []Built
	groups := make(map[statSource]*statSample)
	for i, item := range built {
		check := item.Check
		limited, wrapped := check.(limitedCheck)
		if wrapped {
			check = limited.Check
		}
		command, ok := check.(commandCheck)
		if !ok {
			continue
		}
		key, match := command.statSource()
		if !match {
			continue
		}
		if shared == nil {
			shared = slices.Clone(built)
		}
		sample := groups[key]
		if sample == nil {
			sample = &statSample{runner: command.runner, args: []string{"-1", "-j"}}
			groups[key] = sample
		}
		sample.args = append(sample.args, command.argv[3:]...)
		command.runner = sample
		if wrapped {
			limited.Check = command
			shared[i].Check = limited
		} else {
			shared[i].Check = command
		}
	}
	if shared != nil {
		return shared
	}
	return built
}
