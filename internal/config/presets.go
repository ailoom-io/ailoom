package config

import (
	"fmt"
	"sort"
	"strings"
)

const (
	safeModelNamePattern     = `^[A-Za-z0-9._:/-]+$`
	safeContainerNamePattern = `^ailoom-[A-Za-z0-9._-]+$`
	safeK8sResourcePattern   = `^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$`
	safeTailLinesPattern     = `^[1-9][0-9]{0,3}$`
)

// actionPresetCatalog 定义节点可直接启用的标准白名单动作包（全部跨平台无 shell 执行）。
var actionPresetCatalog = map[string][]ActionConfig{
	"lmstudio": {
		{
			Name:        "lms_server_start",
			Description: "Start local LM Studio OpenAI API server",
			Command:     []string{"lms", "server", "start"},
			TimeoutSec:  15,
		},
		{
			Name:        "lms_server_stop",
			Description: "Stop local LM Studio OpenAI API server",
			Command:     []string{"lms", "server", "stop"},
			TimeoutSec:  15,
		},
		{
			Name:        "lms_ls",
			Description: "List downloaded models available in LM Studio",
			Command:     []string{"lms", "ls"},
			TimeoutSec:  15,
		},
		{
			Name:        "lms_ps",
			Description: "List currently loaded models in LM Studio",
			Command:     []string{"lms", "ps"},
			TimeoutSec:  15,
		},
		{
			Name:        "lms_load",
			Description: "Load a specific model into LM Studio memory",
			Command:     []string{"lms", "load", "{{model}}", "--yes"},
			Params: map[string]ParamRule{
				"model": {Pattern: safeModelNamePattern, Required: true},
			},
			TimeoutSec: 120,
		},
		{
			Name:        "lms_unload",
			Description: "Unload a specific model from LM Studio memory",
			Command:     []string{"lms", "unload", "{{model}}"},
			Params: map[string]ParamRule{
				"model": {Pattern: safeModelNamePattern, Required: true},
			},
			TimeoutSec: 20,
		},
		{
			Name:        "lms_unload_all",
			Description: "Unload all loaded models from LM Studio",
			Command:     []string{"lms", "unload", "--all"},
			TimeoutSec:  20,
		},
	},
	"ollama": {
		{
			Name:        "ollama_list",
			Description: "List locally installed Ollama models",
			Command:     []string{"ollama", "list"},
			TimeoutSec:  15,
		},
		{
			Name:        "ollama_ps",
			Description: "List currently running Ollama models",
			Command:     []string{"ollama", "ps"},
			TimeoutSec:  15,
		},
		{
			Name:        "ollama_pull",
			Description: "Pull a model from Ollama registry",
			Command:     []string{"ollama", "pull", "{{model}}"},
			Params: map[string]ParamRule{
				"model": {Pattern: safeModelNamePattern, Required: true},
			},
			TimeoutSec: 600,
		},
		{
			Name:        "ollama_stop",
			Description: "Stop a running Ollama model to release VRAM",
			Command:     []string{"ollama", "stop", "{{model}}"},
			Params: map[string]ParamRule{
				"model": {Pattern: safeModelNamePattern, Required: true},
			},
			TimeoutSec: 20,
		},
		{
			Name:        "ollama_rm",
			Description: "Remove a downloaded Ollama model",
			Command:     []string{"ollama", "rm", "{{model}}"},
			Params: map[string]ParamRule{
				"model": {Pattern: safeModelNamePattern, Required: true},
			},
			TimeoutSec: 30,
		},
	},
	"nvidia": {
		{
			Name:        "gpu_status",
			Description: "Query local NVIDIA GPU utilization, VRAM and temperature",
			Command: []string{
				"nvidia-smi",
				"--query-gpu=index,name,utilization.gpu,memory.used,memory.total,temperature.gpu",
				"--format=csv,noheader",
			},
			TimeoutSec:     8,
			MaxOutputBytes: 16384,
		},
		{
			Name:        "gpu_processes",
			Description: "List active GPU compute processes and VRAM usage",
			Command: []string{
				"nvidia-smi",
				"--query-compute-apps=pid,process_name,used_memory",
				"--format=csv,noheader",
			},
			TimeoutSec:     8,
			MaxOutputBytes: 16384,
		},
	},
	"docker": {
		{
			Name:        "docker_ps",
			Description: "List AILoom-managed Docker inference containers",
			Command:     []string{"docker", "ps", "--filter", "label=ailoom.managed=true", "--format", "table {{.Names}}\t{{.Image}}\t{{.Status}}\t{{.Ports}}"},
			TimeoutSec:  10,
		},
		{
			Name:        "docker_logs",
			Description: "Fetch recent logs of an AILoom-managed Docker container",
			Command:     []string{"docker", "logs", "--tail", "{{tail}}", "{{container}}"},
			Params: map[string]ParamRule{
				"container": {Pattern: safeContainerNamePattern, Required: true},
				"tail":      {Pattern: safeTailLinesPattern, Required: true},
			},
			TimeoutSec:     15,
			MaxOutputBytes: 65536,
		},
		{
			Name:        "docker_restart",
			Description: "Restart an AILoom-managed Docker container",
			Command:     []string{"docker", "restart", "{{container}}"},
			Params: map[string]ParamRule{
				"container": {Pattern: safeContainerNamePattern, Required: true},
			},
			TimeoutSec: 30,
		},
	},
	"k8s": {
		{
			Name:        "k8s_pods",
			Description: "List AILoom-managed Kubernetes Pods in a namespace",
			Command:     []string{"kubectl", "get", "pods", "-n", "{{namespace}}", "-l", "app.kubernetes.io/managed-by=ailoom", "-o", "wide"},
			Params: map[string]ParamRule{
				"namespace": {Pattern: safeK8sResourcePattern, Required: true},
			},
			TimeoutSec: 15,
		},
		{
			Name:        "k8s_logs",
			Description: "Fetch recent logs of an AILoom-managed Kubernetes Pod",
			Command:     []string{"kubectl", "logs", "-n", "{{namespace}}", "--tail", "{{tail}}", "{{pod}}"},
			Params: map[string]ParamRule{
				"namespace": {Pattern: safeK8sResourcePattern, Required: true},
				"pod":       {Pattern: safeK8sResourcePattern, Required: true},
				"tail":      {Pattern: safeTailLinesPattern, Required: true},
			},
			TimeoutSec:     15,
			MaxOutputBytes: 65536,
		},
	},
}

// ValidActionPresets 返回全部内置标准动作包名称（有序）。
func ValidActionPresets() []string {
	out := make([]string, 0, len(actionPresetCatalog))
	for name := range actionPresetCatalog {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func cloneActionConfig(a ActionConfig) ActionConfig {
	a.Command = append([]string(nil), a.Command...)
	if len(a.Params) > 0 {
		p := make(map[string]ParamRule, len(a.Params))
		for k, v := range a.Params {
			p[k] = v
		}
		a.Params = p
	}
	return a
}

// ExpandActionPresets 将声明的标准动作包展开并与自定义 actions 合并（同名自定义动作覆盖预设）。
func ExpandActionPresets(presets []string, custom []ActionConfig) ([]ActionConfig, error) {
	byName := make(map[string]int)
	out := make([]ActionConfig, 0, len(custom))

	seenPresets := make(map[string]struct{}, len(presets))
	for _, raw := range presets {
		key := strings.ToLower(strings.TrimSpace(raw))
		if key == "" {
			continue
		}
		if _, dup := seenPresets[key]; dup {
			continue
		}
		seenPresets[key] = struct{}{}
		pack, ok := actionPresetCatalog[key]
		if !ok {
			return nil, fmt.Errorf("agent config: unknown action_preset %q (supported: %s)", raw, strings.Join(ValidActionPresets(), "|"))
		}
		for _, act := range pack {
			cloned := cloneActionConfig(act)
			if idx, exists := byName[cloned.Name]; exists {
				out[idx] = cloned
			} else {
				byName[cloned.Name] = len(out)
				out = append(out, cloned)
			}
		}
	}

	for _, act := range custom {
		cloned := cloneActionConfig(act)
		if idx, exists := byName[cloned.Name]; exists {
			out[idx] = cloned
		} else {
			byName[cloned.Name] = len(out)
			out = append(out, cloned)
		}
	}
	return out, nil
}
