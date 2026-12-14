package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ailoom-io/ailoom/internal/agent"
	"github.com/ailoom-io/ailoom/internal/config"
	"github.com/ailoom-io/ailoom/internal/hub"
	"github.com/ailoom-io/ailoom/pkg/security"
)

// TestDeploymentStrategy 验证 P1-8 部署策略的端到端链路：
//  1. replicas=2 + strategy=spread 会把副本打散到不同节点，且副本全部 running；
//  2. 部署出来的实例按 <node>/deployed-<model>-<idx> 注册，出现在 /v1/models 并可被路由；
//  3. weight=0 时该部署的副本不接流量（请求直接 503），恢复 100 后重新参与路由；
//  4. 滚动重启让 Revision 前移；
//  5. 卸载后实例从 /v1/models 消失。
func TestDeploymentStrategy(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hubSrv, err := hub.New(&config.HubConfig{
		GRPCListenAddr:       "127.0.0.1:0",
		HTTPListenAddr:       "127.0.0.1:0",
		HeartbeatIntervalSec: 1,
		TLS:                  security.Config{Mode: security.ModeInsecure},
	})
	if err != nil {
		t.Fatalf("hub.New failed: %v", err)
	}
	go func() { _ = hubSrv.Run(ctx) }()

	deadline := time.Now().Add(5 * time.Second)
	for hubSrv.GRPCAddr() == "" || hubSrv.HTTPAddr() == "" {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for hub to bind addresses")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 两个可部署节点（Docker 未启用 → 部署降级为 simulated，端口仍真实回传）。
	for _, nodeID := range []string{"edge-dep-01", "edge-dep-02"} {
		agCfg := &config.AgentConfig{
			NodeID:       nodeID,
			HubAddr:      hubSrv.GRPCAddr(),
			Role:         "edge",
			Capabilities: []string{"infer", "deploy"},
			TLS:          security.Config{Mode: security.ModeInsecure},
		}
		if err := agCfg.Validate(); err != nil {
			t.Fatalf("agent config validate failed: %v", err)
		}
		ag, err := agent.New(agCfg)
		if err != nil {
			t.Fatalf("agent.New failed: %v", err)
		}
		go func() { _ = ag.Run(ctx) }()
	}

	baseHTTP := "http://" + hubSrv.HTTPAddr()

	waitFor := func(what string, cond func() bool) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if cond() {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("timed out waiting for %s", what)
	}

	apiJSON := func(method, path, body string) (int, []byte) {
		t.Helper()
		req, err := http.NewRequest(method, baseHTTP+path, bytes.NewBufferString(body))
		if err != nil {
			t.Fatalf("build request %s %s: %v", method, path, err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s failed: %v", method, path, err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	modelsBody := func() string {
		t.Helper()
		resp, err := http.Get(baseHTTP + "/v1/models")
		if err != nil {
			t.Fatalf("GET /v1/models failed: %v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return string(raw)
	}

	// 部署前必须等两个可部署节点完成注册，否则放置器看不到任何落点。
	waitFor("both deploy-capable nodes to register", func() bool {
		resp, err := http.Get(baseHTTP + "/api/v1/nodes")
		if err != nil {
			return false
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		body := string(raw)
		return strings.Contains(body, "edge-dep-01") && strings.Contains(body, "edge-dep-02") &&
			strings.Contains(body, "deploy")
	})

	chat := func(model string) (int, string) {
		t.Helper()
		body := `{"model":"` + model + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`
		code, raw := apiJSON(http.MethodPost, "/v1/chat/completions", body)
		return code, string(raw)
	}

	// 1) 多副本 + spread 放置（异步下发返回 202，随后轮询到 running）
	code, raw := apiJSON(http.MethodPost, "/api/v1/deployments",
		`{"name":"svc-dep","model_id":"mock-deploy","engine":"vllm","replicas":2,"strategy":"spread","weight":100}`)
	if code != http.StatusAccepted {
		t.Fatalf("create deployment returned %d: %s", code, string(raw))
	}
	type depView struct {
		ID         string `json:"id"`
		Status     string `json:"status"`
		Degraded   bool   `json:"degraded"`
		Revision   int    `json:"revision"`
		ReplicaSet []struct {
			NodeID     string `json:"node_id"`
			InstanceID string `json:"instance_id"`
			Port       int    `json:"port"`
			Status     string `json:"status"`
		} `json:"replica_set"`
	}
	var dep depView
	if err := json.Unmarshal(raw, &dep); err != nil {
		t.Fatalf("decode deployment: %v (%s)", err, string(raw))
	}
	waitFor("async deployment to reach running", func() bool {
		_, listRaw := apiJSON(http.MethodGet, "/api/v1/deployments", "")
		var list struct {
			Deployments []depView `json:"deployments"`
		}
		if err := json.Unmarshal(listRaw, &list); err != nil {
			return false
		}
		for _, item := range list.Deployments {
			if item.ID == dep.ID && item.Status == "running" && !item.Degraded {
				dep = item
				return true
			}
		}
		return false
	})
	if len(dep.ReplicaSet) != 2 {
		t.Fatalf("expected 2 replicas, got %d: %s", len(dep.ReplicaSet), string(raw))
	}
	if dep.Status != "running" || dep.Degraded {
		t.Fatalf("expected running without degraded, got status=%s degraded=%v", dep.Status, dep.Degraded)
	}
	if dep.ReplicaSet[0].NodeID == dep.ReplicaSet[1].NodeID {
		t.Fatalf("spread 策略应把副本打散到不同节点，实际都在 %s", dep.ReplicaSet[0].NodeID)
	}
	for i, r := range dep.ReplicaSet {
		if r.Status != "running" {
			t.Fatalf("replica %d expected running, got %s", i, r.Status)
		}
		if r.Port <= 0 {
			t.Fatalf("replica %d expected a reported port, got %d", i, r.Port)
		}
	}

	// 2) 部署实例注册进 /v1/models，说明它已可被路由（不再「部署完就消失」）
	for _, r := range dep.ReplicaSet {
		want := "instance:" + r.InstanceID
		waitFor("deployed instance "+want+" in /v1/models", func() bool {
			return strings.Contains(modelsBody(), want)
		})
	}

	// 3) 权重 0 → 副本不接流量
	code, raw = apiJSON(http.MethodPost, "/api/v1/deployments/weight",
		`{"id":"`+dep.ID+`","weight":0}`)
	if code != http.StatusOK {
		t.Fatalf("update weight returned %d: %s", code, string(raw))
	}
	if code, body := chat("mock-deploy"); code != http.StatusServiceUnavailable {
		t.Fatalf("weight=0 应无候选节点（503），实际 %d: %s", code, body)
	}

	// 4) 权重恢复 → 重新参与路由；实例是 simulated（无监听），因此请求走到节点后失败（502）
	code, raw = apiJSON(http.MethodPost, "/api/v1/deployments/weight",
		`{"id":"`+dep.ID+`","weight":100}`)
	if code != http.StatusOK {
		t.Fatalf("update weight returned %d: %s", code, string(raw))
	}
	if code, body := chat("mock-deploy"); code != http.StatusBadGateway {
		t.Fatalf("weight=100 应尝试路由到部署实例（502），实际 %d: %s", code, body)
	}

	// 5) 滚动重启：全部副本成功后 Revision 前移
	code, raw = apiJSON(http.MethodPost, "/api/v1/deployments/restart", `{"id":"`+dep.ID+`"}`)
	if code != http.StatusOK {
		t.Fatalf("rolling restart returned %d: %s", code, string(raw))
	}
	var restarted struct {
		Status   string `json:"status"`
		Degraded bool   `json:"degraded"`
		Revision int    `json:"revision"`
	}
	if err := json.Unmarshal(raw, &restarted); err != nil {
		t.Fatalf("decode restart: %v (%s)", err, string(raw))
	}
	if restarted.Revision != dep.Revision+1 || restarted.Degraded || restarted.Status != "running" {
		t.Fatalf("unexpected restart result: %s", string(raw))
	}

	// 6) 卸载后实例从 /v1/models 消失
	code, raw = apiJSON(http.MethodDelete, "/api/v1/deployments?id="+dep.ID, "")
	if code != http.StatusOK {
		t.Fatalf("stop deployment returned %d: %s", code, string(raw))
	}
	for _, r := range dep.ReplicaSet {
		want := "instance:" + r.InstanceID
		waitFor("deployed instance "+want+" to be unregistered", func() bool {
			return !strings.Contains(modelsBody(), want)
		})
	}
}
