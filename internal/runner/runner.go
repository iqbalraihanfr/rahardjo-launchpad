package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

const SampleImage = "busybox:1.37"

type Template struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Image       string `json:"image"`
	Description string `json:"description"`
}

type HardeningReport struct {
	Mode                  string `json:"mode"`
	DockerSocketMounted   bool   `json:"dockerSocketMounted"`
	ReadOnlyRootfs        bool   `json:"readOnlyRootfs"`
	NonRootUser           string `json:"nonRootUser"`
	CapDropAll            bool   `json:"capDropAll"`
	NoNewPrivileges       bool   `json:"noNewPrivileges"`
	NetworkMode           string `json:"networkMode"`
	MemoryLimit           string `json:"memoryLimit"`
	CPUQuota              string `json:"cpuQuota"`
	PIDsLimit             int    `json:"pidsLimit"`
	AllowlistTemplateOnly bool   `json:"allowlistTemplateOnly"`
}

type SecurityCheck struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail"`
}

type SecurityAdvisor struct {
	Score      int             `json:"score"`
	RunnerMode string          `json:"runnerMode"`
	AppEnv     string          `json:"appEnv"`
	OpenIssues int             `json:"openIssues"`
	Checks     []SecurityCheck `json:"checks"`
}

type Runner interface {
	Mode() string
	Templates() []Template
	Start(ctx context.Context, ownerID, depID, templateID string) (containerName string, hardening HardeningReport, err error)
	Inspect(ctx context.Context, containerName string) (running bool, err error)
	Logs(ctx context.Context, containerName string) (string, error)
	Stop(ctx context.Context, containerName string) error
}

var allowlistedTemplates = []Template{
	{
		ID:          "heartbeat-worker",
		Name:        "Heartbeat Worker",
		Image:       SampleImage,
		Description: "Hardened non-root BusyBox worker writing periodic heartbeat logs (TTL 15m).",
	},
	{
		ID:          "sleep-sandbox",
		Name:        "Isolated Sleep Pod",
		Image:       SampleImage,
		Description: "Minimal read-only, network-isolated BusyBox container (TTL 15m).",
	},
}

func IsAllowedTemplate(id string) bool {
	for _, t := range allowlistedTemplates {
		if t.ID == id {
			return true
		}
	}
	return false
}

func baseHardening(mode string) HardeningReport {
	return HardeningReport{
		Mode:                  mode,
		DockerSocketMounted:   false,
		ReadOnlyRootfs:        true,
		NonRootUser:           "65534:65534",
		CapDropAll:            true,
		NoNewPrivileges:       true,
		NetworkMode:           "none",
		MemoryLimit:           "32m",
		CPUQuota:              "0.10",
		PIDsLimit:             16,
		AllowlistTemplateOnly: true,
	}
}

// ComputeSecurityAdvisor evaluates active runtime isolation and hardening posture (0-100).
func ComputeSecurityAdvisor(appEnv, runnerMode string) SecurityAdvisor {
	prodIsolated := !(strings.EqualFold(appEnv, "production") && runnerMode == "local-docker")
	runnerDetail := "Production web process never mounts /var/run/docker.sock; Pods run in safe sandbox simulation."
	if runnerMode == "local-docker" {
		runnerDetail = "Running on isolated local Colima Docker with strict cgroup/namespace flags (non-prod)."
	}

	checks := []SecurityCheck{
		{
			ID:     "allowlist_templates",
			Label:  "Allowlisted Templates Only",
			Passed: true,
			Detail: "No user-supplied container image or arbitrary shell command accepted.",
		},
		{
			ID:     "non_root_and_readonly",
			Label:  "Non-Root & Read-Only RootFS",
			Passed: true,
			Detail: "--user 65534:65534 with --read-only filesystem enforced.",
		},
		{
			ID:     "caps_and_privs",
			Label:  "Drop All Capabilities + No New Privs",
			Passed: true,
			Detail: "--cap-drop=ALL and --security-opt=no-new-privileges.",
		},
		{
			ID:     "network_and_cgroups",
			Label:  "Network=None & Strict Cgroup Limits",
			Passed: true,
			Detail: "--network=none, --memory=32m, --cpus=0.10, --pids-limit=16.",
		},
		{
			ID:     "prod_socket_isolation",
			Label:  "Control Plane / Docker Socket Isolation",
			Passed: prodIsolated,
			Detail: runnerDetail,
		},
	}

	score := 0
	openIssues := 0
	for _, c := range checks {
		if c.Passed {
			score += 20
		} else {
			openIssues++
		}
	}

	return SecurityAdvisor{
		Score:      score,
		RunnerMode: runnerMode,
		AppEnv:     appEnv,
		OpenIssues: openIssues,
		Checks:     checks,
	}
}

// SimulatedRunner runs safely without touching any Docker socket (used in production web deployments).
type SimulatedRunner struct{}

func NewSimulated() *SimulatedRunner { return &SimulatedRunner{} }

func (r *SimulatedRunner) Mode() string          { return "simulated" }
func (r *SimulatedRunner) Templates() []Template { return append([]Template{}, allowlistedTemplates...) }

func (r *SimulatedRunner) Start(_ context.Context, _, depID, templateID string) (string, HardeningReport, error) {
	if !IsAllowedTemplate(templateID) {
		return "", HardeningReport{}, errors.New("template not in allowlist")
	}
	return "sim-" + depID, baseHardening("simulated"), nil
}

func (r *SimulatedRunner) Inspect(_ context.Context, _ string) (bool, error) {
	return false, nil
}

func (r *SimulatedRunner) Logs(_ context.Context, containerName string) (string, error) {
	return fmt.Sprintf("[simulated-runner] container=%s\nNo Docker socket is mounted on the public web host.\nRun locally with LAUNCHPAD_LOCAL_DOCKER=1 to stream live BusyBox logs.", containerName), nil
}

func (r *SimulatedRunner) Stop(_ context.Context, _ string) error {
	return nil
}

// LocalDockerRunner launches hardened ephemeral BusyBox pods on a local isolated Docker daemon.
type LocalDockerRunner struct{}

func NewLocalDocker() *LocalDockerRunner { return &LocalDockerRunner{} }

func (r *LocalDockerRunner) Mode() string { return "local-docker" }
func (r *LocalDockerRunner) Templates() []Template {
	return append([]Template{}, allowlistedTemplates...)
}

func (r *LocalDockerRunner) Start(ctx context.Context, ownerID, depID, templateID string) (string, HardeningReport, error) {
	if !IsAllowedTemplate(templateID) {
		return "", HardeningReport{}, errors.New("template not in allowlist")
	}
	name := "launchpad-" + depID
	args := []string{
		"run", "--pull=never", "--rm", "-d",
		"--label", "dev.rahardjo.launchpad=demo",
		"--label", "dev.rahardjo.owner=" + ownerID,
		"--name", name,
		"--network=none",
		"--read-only",
		"--user", "65534:65534",
		"--cap-drop=ALL",
		"--security-opt=no-new-privileges",
		"--pids-limit=16",
		"--memory=32m",
		"--cpus=0.10",
		SampleImage,
	}
	if templateID == "heartbeat-worker" {
		args = append(args, "sh", "-c", fmt.Sprintf(`i=0; while [ $i -lt 300 ]; do i=$((i+1)); echo "pod-heartbeat id=%s tick=$i"; sleep 3; done`, depID))
	} else {
		args = append(args, "sleep", "900")
	}

	if out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput(); err != nil {
		return "", HardeningReport{}, fmt.Errorf("docker run: %w: %s", err, strings.TrimSpace(string(out)))
	}

	running, err := r.Inspect(ctx, name)
	if err != nil || !running {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = exec.CommandContext(cleanCtx, "docker", "rm", "-f", name).Run()
		return "", HardeningReport{}, errors.New("container did not report running state")
	}
	return name, baseHardening("local-docker"), nil
}

func (r *LocalDockerRunner) Inspect(ctx context.Context, containerName string) (bool, error) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "docker", "inspect", "--format", "{{.State.Running}}", containerName).Output()
	if err != nil {
		return false, nil
	}
	return strings.TrimSpace(string(out)) == "true", nil
}

func (r *LocalDockerRunner) Logs(ctx context.Context, containerName string) (string, error) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "docker", "logs", "--tail", "25", containerName).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("docker logs: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func (r *LocalDockerRunner) Stop(ctx context.Context, containerName string) error {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(cctx, "docker", "rm", "-f", containerName).CombinedOutput()
	if err != nil && !strings.Contains(string(out), "No such container") {
		return fmt.Errorf("docker rm -f: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}
