package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/logging"
)

const (
	dockerManagedLabel  = "ailoom.managed"
	dockerNodeLabel     = "ailoom.node"
	dockerModelLabel    = "ailoom.model"
	dockerEngineLabel   = "ailoom.engine"
	dockerReplicaLabel  = "ailoom.replica"
	dockerHostPortLabel = "ailoom.host_port"
	dockerInPortLabel   = "ailoom.in_port"
)

// dockerExecutor 用本机 docker CLI 落地副本：容器名固定前缀 ailoom-，并写入结构化托管标签，
// 支持 Agent 重启后自动扫描恢复存活容器路由；命令参数全部来自固定模板，不进入 shell 解析。
type dockerExecutor struct {
	nodeID    string
	cfg       config.DockerConfig
	modelRoot string
	run       runCmdFunc
	logger    *logging.Logger
}

func newDockerExecutor(nodeID string, cfg config.DockerConfig, modelRoot string, logger *logging.Logger) *dockerExecutor {
	return &dockerExecutor{nodeID: nodeID, cfg: cfg, modelRoot: modelRoot, run: execRun, logger: logger}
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

	args := []string{
		"run", "-d",
		"--name", spec.WorkloadName,
		"--restart", "unless-stopped",
		"--label", dockerManagedLabel + "=true",
		"--label", dockerNodeLabel + "=" + e.nodeID,
		"--label", dockerModelLabel + "=" + spec.ModelID,
		"--label", dockerEngineLabel + "=" + spec.Engine,
		"--label", fmt.Sprintf("%s=%d", dockerReplicaLabel, spec.ReplicaIndex),
		"--label", fmt.Sprintf("%s=%d", dockerHostPortLabel, spec.HostPort),
		"--label", fmt.Sprintf("%s=%d", dockerInPortLabel, spec.InPort),
	}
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

// Reconcile 扫描本机运行中的受管 Docker 容器（ailoom.managed=true），
// 在 Agent 进程重启后自动找回之前的推理容器，避免显存/端口泄露与路由丢失。
func (e *dockerExecutor) Reconcile(ctx context.Context) ([]ReconciledWorkload, error) {
	psArgs := []string{"ps", "-q", "--filter", "label=" + dockerManagedLabel + "=true"}
	if e.nodeID != "" {
		psArgs = append(psArgs, "--filter", "label="+dockerNodeLabel+"="+e.nodeID)
	}
	qCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rawIDs, err := e.run(qCtx, nil, "docker", psArgs...)
	if err != nil {
		return nil, fmt.Errorf("docker ps reconcile: %w", err)
	}
	ids := strings.Fields(strings.TrimSpace(string(rawIDs)))
	if len(ids) == 0 {
		return nil, nil
	}

	inspectArgs := append([]string{"inspect"}, ids...)
	rawJSON, err := e.run(qCtx, nil, "docker", inspectArgs...)
	if err != nil {
		return nil, fmt.Errorf("docker inspect reconcile: %w", err)
	}
	var inspected []struct {
		ID    string `json:"Id"`
		Name  string `json:"Name"`
		State struct {
			Running bool `json:"Running"`
		} `json:"State"`
		Config struct {
			Labels map[string]string `json:"Labels"`
		} `json:"Config"`
	}
	if err := json.Unmarshal(rawJSON, &inspected); err != nil {
		return nil, fmt.Errorf("parse docker inspect json: %w", err)
	}

	out := make([]ReconciledWorkload, 0, len(inspected))
	for _, c := range inspected {
		if !c.State.Running {
			continue
		}
		lbl := c.Config.Labels
		if lbl[dockerManagedLabel] != "true" {
			continue
		}
		if e.nodeID != "" && lbl[dockerNodeLabel] != "" && lbl[dockerNodeLabel] != e.nodeID {
			continue
		}
		modelID := strings.TrimSpace(lbl[dockerModelLabel])
		hostPort, _ := strconv.Atoi(strings.TrimSpace(lbl[dockerHostPortLabel]))
		if modelID == "" || hostPort <= 0 {
			continue
		}
		repIdx, _ := strconv.Atoi(strings.TrimSpace(lbl[dockerReplicaLabel]))
		inPort, _ := strconv.Atoi(strings.TrimSpace(lbl[dockerInPortLabel]))
		out = append(out, ReconciledWorkload{
			WorkloadName: strings.TrimPrefix(c.Name, "/"),
			InstanceID:   c.ID,
			ModelID:      modelID,
			Engine:       normalizeEngine(lbl[dockerEngineLabel]),
			ReplicaIndex: repIdx,
			HostPort:     hostPort,
			InPort:       inPort,
			Runtime:      "docker",
		})
	}
	return out, nil
}
