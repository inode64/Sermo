package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"sermo/internal/execx"
)

const (
	// SudoPath is the sudo that runs the helper; a request never chooses it.
	SudoPath = "/usr/bin/sudo"
	// InstalledSermoctl is the exact program the sudoers rule grants, and
	// the one the root helper checks that only root can change.
	InstalledSermoctl = "/usr/bin/sermoctl"
	// callCeiling outlasts the helper's own ceiling, which ends it first.
	callCeiling = commandCeiling + time.Minute
)

var errHelper = errors.New("the root helper failed; check the sudoers rule for sermoctl mcp-helper, sermo.yml and the local authpriv log")

// helperEnvironment is all the helper inherits; sudo's env_reset clears the
// rest again.
func helperEnvironment() []string {
	return []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C", "LANG=C"}
}

// SudoCaller runs each request in `sudo -n -- /usr/bin/sermoctl mcp-helper
// [--client=NAME]`, the root helper that checks it against the policy again.
// The client is one argument, so a sudoers rule can pin it.
func SudoCaller(runner execx.InputEnvRunner, client string) Caller {
	args := []string{"-n", "--", InstalledSermoctl, HelperCommand}
	if client != "" {
		args = append(args, "--client="+client)
	}
	return func(ctx context.Context, request Request) (Reply, error) {
		input, err := json.Marshal(request)
		if err != nil {
			return Reply{}, fmt.Errorf("encode the MCP request: %w", err)
		}
		ctx, cancel := context.WithTimeout(ctx, callCeiling)
		defer cancel()
		// A helper that refuses to serve exits non-zero but still answers why;
		// sudo's own failures leave no answer.
		result, _ := runner.RunInputEnv(ctx, string(input)+"\n", helperEnvironment(), SudoPath, args...)
		var reply Reply
		if err := decodeLimited(strings.NewReader(result.Stdout), &reply, replyLimit); err != nil {
			return Reply{}, errHelper
		}
		return reply, nil
	}
}
