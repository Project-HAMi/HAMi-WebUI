package biz

import (
	"context"
	"strings"
	"time"
)

// Read-only; never part of allocation accounting.
type SchedulingPod struct {
	Name, Namespace, UID, SchedulerName, NodeName, Stage string
	CreatedAt                                            time.Time
	ReasonCodes                                          []string
	ReasonSource                                         string
	TotalNodes                                           int32
	ReasonBreakdown                                      []SchedulingReasonBreakdown
	HasUnrecognizedClauses                               bool
	Condition                                            *SchedulingCondition
	Requests                                             []SchedulingContainerRequest
	Gates                                                []string
	Constraints                                          []SchedulingConstraint
	Preallocated                                         bool
	PreallocatedNode                                     string
	BindPhase                                            string
	LastFeedbackAt                                       time.Time
	BindFailureAt                                        time.Time
	BindFailureMessage                                   string
	DiagnosticStage                                      string
	FailureCode                                          string
	AllocatedContainers                                  []string
}

type SchedulingReasonBreakdown struct {
	Code            string
	Source          string
	NodeCount       int32
	CardNumerator   int32
	CardDenominator int32
	ResourceName    string
	Background      bool
	RawClause       string
	ClauseGroup     int32
}

type SchedulingCondition struct {
	Status, Reason, Message string
	TransitionAt            time.Time
	MessageTruncated        bool
}

type SchedulingContainerRequest struct {
	Container, ContainerKind string
	// Observed state for the workload list, not allocations.
	Status       string
	StatusDetail *ContainerStatusDetail
	Resources    []SchedulingResource
}

type SchedulingResource struct {
	Name, Value, Unit, Kind, Vendor string
	AscendTemplate                  *SchedulingAscendTemplate
}

type SchedulingAscendTemplate struct {
	Name          string
	AICorePercent *int32
}

type SchedulingConstraint struct{ Name, Value, Kind string }

type SchedulingEvent struct {
	UID, Reason, Type, Message, Source string
	LastObservedAt                     time.Time
	Count                              int32
	MessageTruncated                   bool
}

type SchedulingEvents struct {
	Items      []SchedulingEvent
	Status     string
	Incomplete bool
	FetchedAt  time.Time
}

type SchedulingNodeLock struct {
	NodeName        string
	NodeUID         string
	RawValue        string
	LockedAt        time.Time
	HolderNamespace string
	HolderPodName   string
	HolderStatus    string
	IsSelfPod       bool
}

type SchedulingDetail struct {
	Pod           *SchedulingPod
	Events        SchedulingEvents
	TargetNodeUID string
	NodeLock      *SchedulingNodeLock
}

type SchedulingRepo interface {
	ListSchedulingPods(context.Context) ([]*SchedulingPod, error)
	GetSchedulingPod(context.Context, string, string, string) (*SchedulingDetail, error)
}

type SchedulingUsecase struct{ repo SchedulingRepo }

func NewSchedulingUsecase(repo SchedulingRepo) *SchedulingUsecase {
	return &SchedulingUsecase{repo: repo}
}

func (uc *SchedulingUsecase) ListSchedulingPods(ctx context.Context) ([]*SchedulingPod, error) {
	return uc.repo.ListSchedulingPods(ctx)
}

func (uc *SchedulingUsecase) GetSchedulingPod(ctx context.Context, namespace, name, uid string) (*SchedulingDetail, error) {
	return uc.repo.GetSchedulingPod(ctx, namespace, name, uid)
}

// FinalizeDiagnosis computes authoritative Pod-level DiagnosticStage and FailureCode
// once on the backend so API callers and UI share a single source of truth.
func (p *SchedulingPod) FinalizeDiagnosis() {
	if p == nil {
		return
	}
	p.DiagnosticStage = ResolveDiagnosticStage(p)
	p.FailureCode = ClassifySchedulingFailureCode(p.DiagnosticStage, p.BindFailureMessage)
}

// ResolveDiagnosticStage returns the canonical Pod-level scheduling diagnostic stage.
func ResolveDiagnosticStage(pod *SchedulingPod) string {
	if pod == nil {
		return "unknown"
	}
	if pod.Stage == "terminating" || pod.Stage == "finished" {
		return pod.Stage
	}
	if pod.Stage == "allocation_failed" {
		if pod.ReasonSource == "kubernetes" && pod.BindPhase != "failed" {
			return "node_admission_failed"
		}
		return "allocation_failed"
	}
	if pod.NodeName != "" {
		// Explicit bind-phase takes precedence over reservation annotations written during Filter.
		if pod.BindPhase == "failed" {
			return "allocation_failed"
		}
		if pod.BindPhase == "allocating" {
			return "allocating"
		}
		if pod.BindPhase == "success" || len(pod.AllocatedContainers) > 0 {
			return "bound"
		}
		return "bound_unobserved"
	}
	if pod.Stage == "bound" || pod.Stage == "gated" || pod.Stage == "unknown" {
		return pod.Stage
	}
	if !pod.BindFailureAt.IsZero() || (pod.PreallocatedNode != "" && strings.TrimSpace(pod.BindFailureMessage) != "") {
		return "bind_failed"
	}
	if pod.PreallocatedNode != "" && pod.BindPhase != "" && pod.BindPhase != "success" {
		return "preallocated"
	}
	return "waiting"
}

// ClassifySchedulingFailureCode derives the structured failure sub-code from a
// bind, allocation, or node-admission diagnostic stage and its failure message.
func ClassifySchedulingFailureCode(diagStage, message string) string {
	lower := strings.ToLower(message)
	switch diagStage {
	case "node_admission_failed":
		return "node_admission_failed"
	case "allocation_failed":
		switch {
		case strings.Contains(lower, "no binding pod found"):
			return "allocation_no_binding_pod"
		case hasNumaRefitEvidence(lower):
			return "allocation_numa_refit"
		case hasMIGFailureEvidence(lower):
			return "allocation_mig"
		default:
			return "allocation_failed"
		}
	case "bind_failed":
		if HasBindNodeLockEvidence(lower) {
			return "bind_node_lock"
		}
		return "bind_failed"
	case "preallocated":
		// Normal pre-bind waiting (hami.io/bind-phase=allocating without failure evidence)
		// is in-progress rather than failed, so failure_code stays empty until a failure occurs.
		if strings.TrimSpace(message) == "" {
			return ""
		}
		if HasBindNodeLockEvidence(lower) {
			return "bind_node_lock"
		}
		return "bind_failed"
	default:
		return ""
	}
}

func hasNumaRefitEvidence(lower string) bool {
	for _, marker := range []string{
		"numa refit",
		"numa-alignment",
		"numa alignment",
		"numa topology",
		"strict numa",
		"refit failed",
	} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return false
}

// HasBindNodeLockEvidence reports whether a lowercased scheduling failure message
// describes HAMi node mutex lock contention during Bind.
func HasBindNodeLockEvidence(lower string) bool {
	if strings.Contains(lower, "mutex.lock") ||
		strings.Contains(lower, "has been locked") ||
		strings.Contains(lower, "lock expired") ||
		strings.Contains(lower, "node lock") ||
		strings.Contains(lower, "to be unlocked") {
		return true
	}
	if idx := strings.Index(lower, "waiting for node"); idx >= 0 {
		return strings.Contains(lower[idx:], "unlock")
	}
	return false
}

func hasMIGFailureEvidence(lower string) bool {
	// "-" is not a word byte, so "mig-parted" matches the scan below.
	for i := 0; i < len(lower); {
		idx := strings.Index(lower[i:], "mig")
		if idx < 0 {
			return false
		}
		pos := i + idx
		leftOK := pos == 0 || !isASCIIWordByte(lower[pos-1])
		end := pos + 3
		rightOK := end == len(lower) || !isASCIIWordByte(lower[end])
		if leftOK && rightOK {
			return true
		}
		i = end
	}
	return false
}

func isASCIIWordByte(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') || b == '_'
}
