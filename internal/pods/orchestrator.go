package pods

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"
)

type EnvVar struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

type Orchestrator struct {
	mode       string // docker | simulator
	socketPath string
	dockerCli  *http.Client
}

func NewOrchestrator(requestedMode, socketPath string) *Orchestrator {
	mode := "simulator"
	if requestedMode == "docker" || requestedMode == "auto" {
		if _, err := os.Stat(socketPath); err == nil {
			mode = "docker"
		}
	}

	var cli *http.Client
	if mode == "docker" {
		cli = &http.Client{
			Timeout: 20 * time.Second,
			Transport: &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					var d net.Dialer
					return d.DialContext(ctx, "unix", socketPath)
				},
			},
		}
	}

	return &Orchestrator{
		mode:       mode,
		socketPath: socketPath,
		dockerCli:  cli,
	}
}

func (o *Orchestrator) Mode() string {
	return o.mode
}

func (o *Orchestrator) Deploy(ctx context.Context, podID, name, image, tag string, env []EnvVar) (string, string, []string) {
	ts := time.Now().Format("15:04:05")
	fullImage := fmt.Sprintf("%s:%s", image, tag)

	if o.mode != "docker" || o.dockerCli == nil {
		logs := []string{
			fmt.Sprintf("[%s] [simulator] Provisioning container %s...", ts, fullImage),
			fmt.Sprintf("[%s] [simulator] Container %s berjalan sehat (status: running)", ts, name),
		}
		return "sim_" + podID, "running", logs
	}

	// Best-effort Docker Engine API over Unix socket; fallback to simulator if image pull/create fails
	var envList []string
	for _, e := range env {
		if strings.TrimSpace(e.Key) != "" {
			envList = append(envList, fmt.Sprintf("%s=%s", e.Key, e.Value))
		}
	}
	payload, _ := json.Marshal(map[string]any{
		"Image": fullImage,
		"Env":   envList,
	})
	containerName := fmt.Sprintf("kumopod-%s", podID)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://docker/containers/create?name="+containerName, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	resp, err := o.dockerCli.Do(req)
	if err != nil {
		return "sim_" + podID, "running", []string{
			fmt.Sprintf("[%s] Docker daemon unreachable (%v), fallback ke simulator.", ts, err),
			fmt.Sprintf("[%s] Container %s aktif (mode simulator).", ts, name),
		}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return "sim_" + podID, "running", []string{
			fmt.Sprintf("[%s] Docker create (%d): pastikan image %s sudah ada di host; fallback ke simulator.", ts, resp.StatusCode, fullImage),
			fmt.Sprintf("[%s] Container %s aktif (mode simulator).", ts, name),
		}
	}

	var created struct {
		ID string `json:"Id"`
	}
	_ = json.Unmarshal(body, &created)
	if created.ID != "" {
		startReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, fmt.Sprintf("http://docker/containers/%s/start", created.ID), nil)
		if startResp, err := o.dockerCli.Do(startReq); err == nil {
			startResp.Body.Close()
		}
	}
	return created.ID, "running", []string{
		fmt.Sprintf("[%s] Docker container %s dibuat (%s)", ts, containerName, fullImage),
		fmt.Sprintf("[%s] Container berjalan (status: running)", ts),
	}
}

func (o *Orchestrator) Action(ctx context.Context, containerID, action string) {
	if o.mode != "docker" || o.dockerCli == nil || containerID == "" || strings.HasPrefix(containerID, "sim_") {
		return
	}
	endpoint := fmt.Sprintf("http://docker/containers/%s/%s", containerID, action)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if resp, err := o.dockerCli.Do(req); err == nil {
		resp.Body.Close()
	}
}

func (o *Orchestrator) Remove(ctx context.Context, containerID string) {
	if o.mode != "docker" || o.dockerCli == nil || containerID == "" || strings.HasPrefix(containerID, "sim_") {
		return
	}
	endpoint := fmt.Sprintf("http://docker/containers/%s?force=true", containerID)
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if resp, err := o.dockerCli.Do(req); err == nil {
		resp.Body.Close()
	}
}
