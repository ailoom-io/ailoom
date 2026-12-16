package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/protocol"
)

const (
	defaultActionTimeout  = 30 * time.Second
	defaultMaxOutputBytes = 64 * 1024
	maxActionParamLen     = 512
)

type compiledAction struct {
	cfg    config.ActionConfig
	params map[string]*regexp.Regexp
}

// SafeExecutor executes strictly whitelisted local actions without invoking a shell.
type SafeExecutor struct {
	actions map[string]compiledAction
}

func NewSafeExecutor(cfgs []config.ActionConfig) (*SafeExecutor, error) {
	m := make(map[string]compiledAction, len(cfgs))
	for _, cfg := range cfgs {
		compiled := compiledAction{
			cfg:    cfg,
			params: make(map[string]*regexp.Regexp, len(cfg.Params)),
		}
		for name, rule := range cfg.Params {
			if rule.Pattern != "" {
				re, err := regexp.Compile(rule.Pattern)
				if err != nil {
					return nil, fmt.Errorf("compile regex for action %q param %q: %w", cfg.Name, name, err)
				}
				compiled.params[name] = re
			}
		}
		m[cfg.Name] = compiled
	}
	return &SafeExecutor{actions: m}, nil
}

func (e *SafeExecutor) Descriptors() []protocol.ActionDescriptor {
	names := make([]string, 0, len(e.actions))
	for name := range e.actions {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]protocol.ActionDescriptor, 0, len(names))
	for _, name := range names {
		act := e.actions[name]
		paramNames := make([]string, 0, len(act.cfg.Params))
		for k := range act.cfg.Params {
			paramNames = append(paramNames, k)
		}
		sort.Strings(paramNames)
		out = append(out, protocol.ActionDescriptor{
			Name:        act.cfg.Name,
			Description: act.cfg.Description,
			ParamNames:  paramNames,
		})
	}
	return out
}

func (e *SafeExecutor) Execute(ctx context.Context, actionName string, params map[string]string) protocol.ActionResult {
	act, ok := e.actions[actionName]
	if !ok {
		return protocol.ActionResult{
			ExitCode:     -1,
			ErrorMessage: fmt.Sprintf("action %q is not whitelisted", actionName),
		}
	}

	// Reject undeclared parameter keys and unsafe control characters/oversized values.
	for k, v := range params {
		if _, declared := act.cfg.Params[k]; !declared {
			return protocol.ActionResult{
				ExitCode:     -1,
				ErrorMessage: fmt.Sprintf("unknown parameter %q is not declared for action %q", k, actionName),
			}
		}
		if len(v) > maxActionParamLen || strings.ContainsAny(v, "\x00\r\n") {
			return protocol.ActionResult{
				ExitCode:     -1,
				ErrorMessage: fmt.Sprintf("parameter %q contains invalid control characters or exceeds %d bytes", k, maxActionParamLen),
			}
		}
	}

	// Validate parameters strictly against local whitelist rules before substituting args.
	for paramName, rule := range act.cfg.Params {
		val, exists := params[paramName]
		if !exists || val == "" {
			if rule.Required {
				return protocol.ActionResult{
					ExitCode:     -1,
					ErrorMessage: fmt.Sprintf("missing required parameter %q", paramName),
				}
			}
			continue
		}
		if re := act.params[paramName]; re != nil && !re.MatchString(val) {
			return protocol.ActionResult{
				ExitCode:     -1,
				ErrorMessage: fmt.Sprintf("parameter %q failed whitelist validation", paramName),
			}
		}
	}

	// Build argument array directly; never pass through /bin/sh or cmd.exe.
	args := make([]string, len(act.cfg.Command))
	for i, token := range act.cfg.Command {
		substituted := token
		for k := range act.cfg.Params {
			placeholder := "{{" + k + "}}"
			if strings.Contains(substituted, placeholder) {
				substituted = strings.ReplaceAll(substituted, placeholder, params[k])
			}
		}
		args[i] = substituted
	}

	timeout := defaultActionTimeout
	if act.cfg.TimeoutSec > 0 {
		timeout = time.Duration(act.cfg.TimeoutSec) * time.Second
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	maxBytes := defaultMaxOutputBytes
	if act.cfg.MaxOutputBytes > 0 {
		maxBytes = act.cfg.MaxOutputBytes
	}

	cmd := exec.CommandContext(execCtx, args[0], args[1:]...)
	stdoutBuf := &limitedBuffer{limit: maxBytes}
	stderrBuf := &limitedBuffer{limit: maxBytes}
	cmd.Stdout = stdoutBuf
	cmd.Stderr = stderrBuf

	err := cmd.Run()
	res := protocol.ActionResult{
		ExitCode: 0,
		Stdout:   stdoutBuf.String(),
		Stderr:   stderrBuf.String(),
	}
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			res.ExitCode = exitErr.ExitCode()
		} else {
			res.ExitCode = -1
		}
		res.ErrorMessage = err.Error()
	}
	return res
}

type limitedBuffer struct {
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	origLen := len(p)
	remain := b.limit - b.buf.Len()
	if remain <= 0 {
		b.truncated = true
		return origLen, nil
	}
	if len(p) > remain {
		b.buf.Write(p[:remain])
		b.truncated = true
		return origLen, nil
	}
	b.buf.Write(p)
	return origLen, nil
}

func (b *limitedBuffer) String() string {
	if b.truncated {
		return b.buf.String() + "\n...[truncated]"
	}
	return b.buf.String()
}
