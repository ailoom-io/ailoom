package agent

import (
	"context"
	"fmt"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/logging"
)

// dockerExecutor 用本机 docker CLI 落地副本：容器名固定前缀 ailoom-，
// 命令参数全部来自固定模板，用户输入不会进入 shell 解析。
type dockerExecutor struct {
	cfg       config.DockerConfig
	modelRoot string
	run       runCmdFunc
	logger    *logging.Logger
}

func newDockerExecutor(cfg config.DockerConfig, modelRoot string, logger *logging.Logger) *dockerExecutor {
	return &dockerExecutor{cfg: cfg, modelRoot: modelRoot, run: execRun, logger: logger}
}

func (e *dockerExecutor) Kind() string { return "docker" }

// Available reports whether the Docker CLI and a reachable daemon are available.
func (e *dockerExecutor) Available(ctx context.Context) bool {
	if !e.cfg.Enabled {
		return false
	}
	if _, err := exec.LookPath("docker"); err != nil {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_, err := e.run(probeCtx, nil, "docker", "info", "--format", "{{.ServerVersion}}")
	return err == nil
}

func (e *dockerExecutor) Deploy(ctx context.Context, spec DeploySpec) (string, error) {
	// 幂等：同名容器先删掉再创建，等价于“重新部署”
	_, _ = e.run(ctx, nil, "docker", "rm", "-f", spec.WorkloadName)

	args := []string{"run", "-d", "--name", spec.WorkloadName, "--restart", "unless-stopped"}
	if len(spec.GPUs) > 0 {
		args = append(args, "--gpus", "device="+joinInts(spec.GPUs))
	} else {
		args = append(args, "--gpus", "all")
	}
	args = append(args, "-v", spec.ModelRoot+":/models:ro")
	if strings.TrimSpace(e.cfg.Network) != "" {
		args = append(args, "--network", e.cfg.Network)
	}
	if len(spec.Env) > 0 {
		keys := make([]string, 0, len(spec.Env))
		for k := range spec.Env {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			args = append(args, "-e", k+"="+spec.Env[k])
		}
	}
	args = append(args, "-p", fmt.Sprintf("127.0.0.1:%d:%d", spec.HostPort, spec.InPort))
	args = append(args, spec.Image)
	args = append(args, spec.Args...)

	runCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	out, err := e.run(runCtx, nil, "docker", args...)
	output := strings.TrimSpace(string(out))
	if err != nil {
		return "", fmt.Errorf("docker run failed: %v (%s)", err, truncate(output, 400))
	}
	instanceID := output
	if idx := strings.IndexAny(instanceID, "\r\n"); idx >= 0 {
		instanceID = instanceID[:idx]
	}
	return instanceID, nil
}

func (e *dockerExecutor) Remove(ctx context.Context, spec DeploySpec) error {
	out, err := e.run(ctx, nil, "docker", "rm", "-f", spec.WorkloadName)
	if err != nil {
		output := strings.TrimSpace(string(out))
		if strings.Contains(output, "No such container") {
			return nil
		}
		return fmt.Errorf("docker rm failed: %v (%s)", err, truncate(output, 400))
	}
	return nil
}
