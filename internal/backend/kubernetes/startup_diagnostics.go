package kubernetes

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/Josh-Archer/unified-ephemeral-runner-broker/internal/backend"
)

type runnerPodStatus struct {
	Phase                 string                  `json:"phase"`
	Reason                string                  `json:"reason"`
	ContainerStatuses     []runnerContainerStatus `json:"containerStatuses"`
	InitContainerStatuses []runnerContainerStatus `json:"initContainerStatuses"`
	Conditions            []podCondition          `json:"conditions"`
}

type runnerContainerStatus struct {
	Name    string `json:"name"`
	ImageID string `json:"imageID"`
	State   struct {
		Running *struct{} `json:"running"`
		Waiting *struct {
			Reason string `json:"reason"`
		} `json:"waiting"`
		Terminated *struct {
			Reason   string `json:"reason"`
			ExitCode *int   `json:"exitCode"`
		} `json:"terminated"`
	} `json:"state"`
}

var podNodeToken = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
var podImageDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func failedPodDiagnostics(node string, status runnerPodStatus, runnerName, requestedJob string) *backend.FinishedRunnerDiagnostics {
	out := &backend.FinishedRunnerDiagnostics{PodPhase: "Failed", PodReason: diagnosticReason(status.Reason)}
	if podNodeToken.MatchString(node) {
		out.Node = node
	}
	if id, err := strconv.ParseInt(requestedJob, 10, 64); err == nil && id > 0 {
		out.RequestedWorkflowJobID = id
	}
	for _, container := range status.ContainerStatuses {
		switch container.Name {
		case runnerName:
			out.Runner = containerDiagnostic(container)
		case dindContainerName:
			out.Dind = containerDiagnostic(container)
		}
	}
	for _, container := range status.InitContainerStatuses {
		if container.Name == dindContainerName {
			out.Dind = containerDiagnostic(container)
		}
	}
	return out
}

func containerDiagnostic(container runnerContainerStatus) backend.RunnerContainerDiagnostics {
	out := backend.RunnerContainerDiagnostics{State: "unknown", Reason: "unknown"}
	// Do not retain arbitrary tags, registry URLs, or CRI strings.
	digest := container.ImageID
	if i := strings.LastIndexByte(digest, '@'); i >= 0 {
		digest = digest[i+1:]
	}
	if podImageDigest.MatchString(digest) {
		out.ImageDigest = digest
	}
	switch state := container.State; {
	case state.Terminated != nil:
		out.State = "terminated"
		out.Reason = diagnosticReason(state.Terminated.Reason)
		if code := state.Terminated.ExitCode; code != nil && *code >= 0 && *code <= 255 {
			out.ExitCode = code
		}
	case state.Waiting != nil:
		out.State = "waiting"
		out.Reason = diagnosticReason(state.Waiting.Reason)
	case state.Running != nil:
		out.State = "running"
	}
	return out
}

func diagnosticReason(reason string) string {
	switch reason {
	case "Completed", "Error", "OOMKilled", "ContainerCannotRun",
		"StartError", "ContainerStatusUnknown", "DeadlineExceeded", "Evicted",
		"NodeLost", "Shutdown", "Preempted", "ImagePullBackOff", "ErrImagePull",
		"InvalidImageName", "CreateContainerConfigError", "CreateContainerError",
		"RunContainerError", "CrashLoopBackOff", "ContainerCreating", "PodInitializing":
		return reason
	default:
		return "unknown"
	}
}
