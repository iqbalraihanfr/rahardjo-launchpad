package runner

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const SampleImage = PinnedSampleImage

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
	IsReal() bool
	IsBreakerOpen() bool
	Templates() []Template
	Start(ctx context.Context, ownerID, depID, templateID string) (containerName string, hardening HardeningReport, err error)
	Inspect(ctx context.Context, containerName string) (running bool, err error)
	InspectBatch(ctx context.Context, containerNames []string) (map[string]InspectState, error)
	Logs(ctx context.Context, ownerID, containerName string) (string, error)
	Stop(ctx context.Context, ownerID, containerName string) error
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
	runnerDetail := "Layanan web berjalan terpisah dari runtime container."
	switch runnerMode {
	case "local-docker":
		runnerDetail = "Container berjalan pada runtime lokal terisolasi dengan pembatasan cgroup ketat."
	case "remote-docker":
		runnerDetail = "Layanan web berjalan terpisah penuh dari worker container terisolasi."
	}

	checks := []SecurityCheck{
		{
			ID:     "allowlist_templates",
			Label:  "Template terverifikasi",
			Passed: true,
			Detail: "Hanya menjalankan template pod resmi yang telah disetujui; tidak menerima image atau perintah bebas.",
		},
		{
			ID:     "non_root_and_readonly",
			Label:  "Eksekusi non-root & filesystem read-only",
			Passed: true,
			Detail: "Container berjalan sebagai pengguna tanpa hak admin dengan root filesystem baca-saja.",
		},
		{
			ID:     "caps_and_privs",
			Label:  "Pembatasan hak akses kernel",
			Passed: true,
			Detail: "Seluruh capability Linux dicabut dan eskalasi hak akses proses diblokir.",
		},
		{
			ID:     "network_and_cgroups",
			Label:  "Isolasi jaringan & batas resource",
			Passed: true,
			Detail: "Akses jaringan keluar dimatikan dengan batas memori 32 MB, 0,10 CPU, dan maksimal 16 proses.",
		},
		{
			ID:     "prod_socket_isolation",
			Label:  "Isolasi runtime container",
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
func (r *SimulatedRunner) IsReal() bool          { return false }
func (r *SimulatedRunner) IsBreakerOpen() bool   { return false }
func (r *SimulatedRunner) Templates() []Template { return append([]Template{}, allowlistedTemplates...) }

func (r *SimulatedRunner) Start(_ context.Context, _, depID, templateID string) (string, HardeningReport, error) {
	if !IsAllowedTemplate(templateID) {
		return "", HardeningReport{}, ErrRunnerRejected
	}
	return "sim-" + depID, baseHardening("simulated"), nil
}

func (r *SimulatedRunner) Inspect(_ context.Context, _ string) (bool, error) {
	return false, nil
}

func (r *SimulatedRunner) InspectBatch(_ context.Context, containerNames []string) (map[string]InspectState, error) {
	states := make(map[string]InspectState, len(containerNames))
	for _, n := range containerNames {
		states[n] = InspectAbsent
	}
	return states, nil
}

func (r *SimulatedRunner) Logs(_ context.Context, _, containerName string) (string, error) {
	return fmt.Sprintf("[sandbox] pod=%s\nMode preview sandbox aktif. Hubungkan worker Docker terisolasi untuk stream log container secara langsung.", containerName), nil
}

func (r *SimulatedRunner) Stop(_ context.Context, _, _ string) error {
	return nil
}

// LocalDockerRunner launches hardened ephemeral BusyBox pods on a local isolated Docker daemon.
type LocalDockerRunner struct {
	startOnce     sync.Once
	startSem      chan struct{}
	Image         string
	MaxContainers int
	ExecDocker    func(ctx context.Context, args ...string) ([]byte, error)
	Now           func() time.Time
}

func NewLocalDocker() *LocalDockerRunner {
	return &LocalDockerRunner{
		startSem:      make(chan struct{}, 1),
		Image:         PinnedSampleImage,
		MaxContainers: GlobalPodCap,
	}
}

func (r *LocalDockerRunner) lockStart(ctx context.Context) error {
	r.startOnce.Do(func() {
		if r.startSem == nil {
			r.startSem = make(chan struct{}, 1)
		}
	})
	select {
	case r.startSem <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *LocalDockerRunner) unlockStart() {
	<-r.startSem
}

func (r *LocalDockerRunner) Mode() string        { return "local-docker" }
func (r *LocalDockerRunner) IsReal() bool        { return true }
func (r *LocalDockerRunner) IsBreakerOpen() bool { return false }
func (r *LocalDockerRunner) Templates() []Template {
	return append([]Template{}, allowlistedTemplates...)
}

func (r *LocalDockerRunner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *LocalDockerRunner) image() string {
	if strings.TrimSpace(r.Image) != "" {
		return strings.TrimSpace(r.Image)
	}
	return PinnedSampleImage
}

func (r *LocalDockerRunner) maxPods() int {
	if r.MaxContainers > 0 {
		return r.MaxContainers
	}
	return GlobalPodCap
}

func (r *LocalDockerRunner) execDocker(ctx context.Context, args ...string) ([]byte, error) {
	if r.ExecDocker != nil {
		return r.ExecDocker(ctx, args...)
	}
	return exec.CommandContext(ctx, "docker", args...).CombinedOutput()
}

type inspectedContainer struct {
	ID             string
	Running        bool
	LaunchpadLabel string
	OwnerLabel     string
}

func (r *LocalDockerRunner) inspectContainer(ctx context.Context, containerName string) (inspectedContainer, error) {
	if !ValidateContainerName(containerName) {
		return inspectedContainer{}, ErrRunnerRejected
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := r.execDocker(
		cctx,
		"container", "inspect",
		"--format", `{{.Id}}	{{.State.Running}}	{{index .Config.Labels "dev.rahardjo.launchpad"}}	{{index .Config.Labels "dev.rahardjo.owner"}}`,
		containerName,
	)
	if err != nil {
		lower := strings.ToLower(string(out) + " " + err.Error())
		if strings.Contains(lower, "no such container") || strings.Contains(lower, "no such object") {
			return inspectedContainer{}, ErrRunnerNotFound
		}
		return inspectedContainer{}, ErrRunnerUnavailable
	}
	trimmed := strings.TrimRight(string(out), "\r\n")
	parts := strings.Split(trimmed, "\t")
	if len(parts) < 3 || strings.TrimSpace(parts[0]) == "" {
		return inspectedContainer{}, ErrRunnerUnavailable
	}
	ownerLabel := ""
	if len(parts) >= 4 {
		ownerLabel = strings.TrimSpace(parts[3])
	}
	return inspectedContainer{
		ID:             strings.TrimSpace(parts[0]),
		Running:        strings.TrimSpace(parts[1]) == "true",
		LaunchpadLabel: strings.TrimSpace(parts[2]),
		OwnerLabel:     ownerLabel,
	}, nil
}

// VerifyImagePresent verifies that the configured pinned sample image is available locally for --pull=never.
func (r *LocalDockerRunner) VerifyImagePresent(ctx context.Context) error {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := r.execDocker(cctx, "image", "inspect", r.image())
	if err != nil {
		return fmt.Errorf("image %s unavailable (%v): %s", r.image(), err, strings.TrimSpace(string(out)))
	}
	return nil
}

// CountDemoContainers counts containers currently running with the demo label.
func (r *LocalDockerRunner) CountDemoContainers(ctx context.Context) (int, error) {
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := r.execDocker(cctx, "ps", "-q", "--filter", "label=dev.rahardjo.launchpad=demo")
	if err != nil {
		return 0, ErrRunnerUnavailable
	}
	count := 0
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.TrimSpace(line) != "" {
			count++
		}
	}
	return count, nil
}

func (r *LocalDockerRunner) Start(ctx context.Context, ownerID, depID, templateID string) (string, HardeningReport, error) {
	if !ValidateDepID(depID) || !ValidateOwnerID(ownerID) || !IsAllowedTemplate(templateID) {
		return "", HardeningReport{}, ErrRunnerRejected
	}
	startCtx, cancel := context.WithTimeout(ctx, 9*time.Second)
	defer cancel()

	name := "launchpad-" + depID

	if err := r.lockStart(startCtx); err != nil {
		return "", HardeningReport{}, ErrRunnerUnavailable
	}
	defer r.unlockStart()

	existing, err := r.inspectContainer(startCtx, name)
	if err == nil {
		if existing.LaunchpadLabel == "demo" && existing.OwnerLabel == ownerID && existing.Running {
			return name, baseHardening(r.Mode()), nil
		}
		return "", HardeningReport{}, ErrRunnerRejected
	}
	if !errors.Is(err, ErrRunnerNotFound) {
		return "", HardeningReport{}, ErrRunnerUnavailable
	}

	activeCount, err := r.CountDemoContainers(startCtx)
	if err != nil {
		return "", HardeningReport{}, err
	}
	if activeCount >= r.maxPods() {
		return "", HardeningReport{}, ErrRunnerCapacity
	}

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
		"--memory-swap=32m",
		"--cpus=0.10",
		"--log-opt", "max-size=1m",
		"--log-opt", "max-file=1",
		r.image(),
	}
	if templateID == "heartbeat-worker" {
		args = append(args, "sh", "-c", fmt.Sprintf(`i=0; while [ $i -lt 300 ]; do i=$((i+1)); echo "pod-heartbeat id=%s tick=$i"; sleep 3; done`, depID))
	} else {
		args = append(args, "sleep", "900")
	}

	if out, err := r.execDocker(startCtx, args...); err != nil {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_, _ = r.execDocker(cleanCtx, "rm", "-f", name)
		cleanCancel()
		return "", HardeningReport{}, fmt.Errorf("%w: %s", ErrRunnerUnavailable, strings.TrimSpace(string(out)))
	}

	info, err := r.inspectContainer(startCtx, name)
	if err != nil || !info.Running || info.LaunchpadLabel != "demo" || info.OwnerLabel != ownerID {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
		target := name
		if info.ID != "" {
			target = info.ID
		}
		_, _ = r.execDocker(cleanCtx, "rm", "-f", target)
		cleanCancel()
		return "", HardeningReport{}, ErrRunnerUnavailable
	}
	return name, baseHardening(r.Mode()), nil
}

func (r *LocalDockerRunner) Inspect(ctx context.Context, containerName string) (bool, error) {
	states, err := r.InspectBatch(ctx, []string{containerName})
	if err != nil {
		return false, err
	}
	return states[containerName] == InspectRunning, nil
}

func (r *LocalDockerRunner) InspectBatch(ctx context.Context, containerNames []string) (map[string]InspectState, error) {
	if len(containerNames) == 0 {
		return map[string]InspectState{}, nil
	}
	if len(containerNames) > MaxInspectBatch {
		return nil, ErrRunnerRejected
	}
	for _, containerName := range containerNames {
		if !ValidateContainerName(containerName) {
			return nil, ErrRunnerRejected
		}
	}

	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := r.execDocker(cctx, "ps", "-a", "--filter", "label=dev.rahardjo.launchpad=demo", "--format", "{{.Names}}\t{{.State}}")
	if err != nil {
		return nil, ErrRunnerUnavailable
	}

	runningSet := make(map[string]bool)
	for _, line := range strings.Split(strings.TrimRight(string(out), "\r\n"), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\t", 2)
		if len(parts) == 2 && strings.TrimSpace(parts[1]) == "running" {
			runningSet[strings.TrimSpace(parts[0])] = true
		}
	}

	states := make(map[string]InspectState, len(containerNames))
	for _, containerName := range containerNames {
		if runningSet[containerName] {
			states[containerName] = InspectRunning
		} else {
			states[containerName] = InspectAbsent
		}
	}
	return states, nil
}

func (r *LocalDockerRunner) Logs(ctx context.Context, ownerID, containerName string) (string, error) {
	if !ValidateContainerName(containerName) || !ValidateOwnerID(ownerID) {
		return "", ErrRunnerRejected
	}
	info, err := r.inspectContainer(ctx, containerName)
	if err != nil {
		return "", err
	}
	if info.LaunchpadLabel != "demo" || info.OwnerLabel != ownerID {
		return "", ErrRunnerNotFound
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := r.execDocker(cctx, "logs", "--tail", "25", info.ID)
	if err != nil {
		return "", ErrRunnerUnavailable
	}
	return strings.TrimSpace(string(out)), nil
}

func (r *LocalDockerRunner) Stop(ctx context.Context, ownerID, containerName string) error {
	if !ValidateContainerName(containerName) || !ValidateOwnerID(ownerID) {
		return ErrRunnerRejected
	}
	info, err := r.inspectContainer(ctx, containerName)
	if err != nil {
		return err
	}
	if info.LaunchpadLabel != "demo" || info.OwnerLabel != ownerID {
		return ErrRunnerNotFound
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := r.execDocker(cctx, "rm", "-f", info.ID)
	if err != nil {
		lower := strings.ToLower(string(out) + " " + err.Error())
		if strings.Contains(lower, "no such container") || strings.Contains(lower, "no such object") {
			return ErrRunnerNotFound
		}
		return ErrRunnerUnavailable
	}
	return nil
}

// ReapExpired removes demo-labelled containers older than maxAge.
func (r *LocalDockerRunner) ReapExpired(ctx context.Context, maxAge time.Duration) (int, error) {
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := r.execDocker(cctx, "ps", "-aq", "--filter", "label=dev.rahardjo.launchpad=demo")
	if err != nil {
		return 0, ErrRunnerUnavailable
	}
	removed := 0
	for _, rawID := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		cid := strings.TrimSpace(rawID)
		if cid == "" {
			continue
		}
		ictx, icancel := context.WithTimeout(ctx, 3*time.Second)
		metaOut, err := r.execDocker(
			ictx,
			"container", "inspect",
			"--format", `{{.Id}}	{{.Created}}	{{index .Config.Labels "dev.rahardjo.launchpad"}}`,
			cid,
		)
		icancel()
		if err != nil {
			continue
		}
		parts := strings.Split(strings.TrimSpace(string(metaOut)), "\t")
		if len(parts) < 3 || strings.TrimSpace(parts[2]) != "demo" {
			continue
		}
		created, err := parseDockerTimestamp(strings.TrimSpace(parts[1]))
		if err != nil {
			continue
		}
		if r.now().Sub(created) > maxAge {
			rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
			_, rmErr := r.execDocker(rctx, "rm", "-f", strings.TrimSpace(parts[0]))
			rcancel()
			if rmErr == nil {
				removed++
			}
		}
	}
	return removed, nil
}

func parseDockerTimestamp(raw string) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339, raw)
}
