package app

import (
	"context"
	"errors"
)

// HarnessBindingContractVersion is the first version of the per-revision
// binding contract from the Harness design (section 4). Bump it only when
// the persisted binding shape changes; old rows stay readable under their
// recorded version.
const HarnessBindingContractVersion = 1

// HarnessBindingPolicyVersion is the first version of the policy snapshot a
// binding is resolved against. It is recorded per binding so a later policy
// change cannot silently reinterpret an old acceptance.
const HarnessBindingPolicyVersion = 1

type HarnessBindingState string

const (
	HarnessBindingStatePending    HarnessBindingState = "pending"
	HarnessBindingStateBound      HarnessBindingState = "bound"
	HarnessBindingStateBlocked    HarnessBindingState = "blocked"
	HarnessBindingStateSuperseded HarnessBindingState = "superseded"
)

type HarnessBindingEvidenceState string

const (
	// HarnessBindingEvidencePending means no verification evidence has been
	// attested for this revision yet.
	HarnessBindingEvidencePending HarnessBindingEvidenceState = "pending"
	// HarnessBindingEvidenceCurrent means the evidence was attested against
	// the latest plan of this revision.
	HarnessBindingEvidenceCurrent HarnessBindingEvidenceState = "current"
	// HarnessBindingEvidenceSuperseded means a later revision was accepted;
	// this revision's evidence must never be reported as current again.
	HarnessBindingEvidenceSuperseded HarnessBindingEvidenceState = "superseded"
)

type HarnessBindingSourceKind string

const (
	HarnessBindingSourceUserMessage      HarnessBindingSourceKind = "user_message"
	HarnessBindingSourceProjectFile      HarnessBindingSourceKind = "project_file"
	HarnessBindingSourceProjectWorkspace HarnessBindingSourceKind = "project_workspace"
	HarnessBindingSourceWorkspace        HarnessBindingSourceKind = "workspace"
	HarnessBindingSourceAttachment       HarnessBindingSourceKind = "attachment"
	HarnessBindingSourceHost             HarnessBindingSourceKind = "host"
)

// HarnessBindingSource identifies one bound source the way design section 4
// requires: target, kind, locator, resolved version, access and evidence
// modes. Only parsed products and authorization version references are
// stored; live ownership, authorization, budget and leases keep their own
// sources of truth.
type HarnessBindingSource struct {
	TargetID        string                   `json:"target_id"`
	Kind            HarnessBindingSourceKind `json:"kind"`
	LocatorRef      string                   `json:"locator_ref,omitempty"`
	RequestedRef    string                   `json:"requested_ref,omitempty"`
	ResolvedVersion string                   `json:"resolved_version,omitempty"`
	AccessMode      string                   `json:"access_mode"`
	EvidenceMode    string                   `json:"evidence_mode"`
}

type HarnessBinding struct {
	TaskID               string                 `json:"task_id"`
	TaskRevision         int64                  `json:"task_revision"`
	ContractVersion      int                    `json:"contract_version"`
	PolicyVersion        int                    `json:"policy_version"`
	AuthorizationVersion int64                  `json:"authorization_version"`
	Intent               string                 `json:"intent"`
	RequiredOutputs      []string               `json:"required_outputs"`
	Sources              []HarnessBindingSource `json:"sources"`
	AllowedEffects       []string               `json:"allowed_effects"`
	State                HarnessBindingState    `json:"state"`
	BindingDigest        string                 `json:"binding_digest"`
	OutcomeVersion       int64                  `json:"outcome_version"`
}

type HarnessBindingRequirementCoverage string

const (
	HarnessBindingRequirementPending   HarnessBindingRequirementCoverage = "pending"
	HarnessBindingRequirementCovered   HarnessBindingRequirementCoverage = "covered"
	HarnessBindingRequirementUncovered HarnessBindingRequirementCoverage = "uncovered"
)

// HarnessBindingRequirement is one requirement of a revision, traced to the
// message or accepted revision it came from, with the source that makes it
// mandatory and the acceptance check that must verify it. A requirement
// without a verifiable source or an acceptance check is uncovered, never
// silently treated as covered.
type HarnessBindingRequirement struct {
	RequirementID       string                            `json:"requirement_id"`
	Statement           string                            `json:"statement"`
	SourceKind          string                            `json:"source_kind"`
	SourceMessageID     string                            `json:"source_message_id,omitempty"`
	SourceLocatorRef    string                            `json:"source_locator_ref,omitempty"`
	SourceContentSHA256 string                            `json:"source_content_sha256,omitempty"`
	AcceptanceCheckID   string                            `json:"acceptance_check_id,omitempty"`
	CoverageState       HarnessBindingRequirementCoverage `json:"coverage_state"`
}

type HarnessBindingResourceKind string

const (
	HarnessBindingResourceProjectWorkspace HarnessBindingResourceKind = "project_workspace"
	HarnessBindingResourceWorkspace        HarnessBindingResourceKind = "workspace"
	HarnessBindingResourceAttachment       HarnessBindingResourceKind = "attachment"
	HarnessBindingResourceHost             HarnessBindingResourceKind = "host"
)

// HarnessBindingResource is one read/write resource, deliverable or
// acceptance input bound to a revision together with the version and digest
// it was accepted at. A later change to the live resource is a conflict, not
// a silent adoption.
type HarnessBindingResource struct {
	Kind            HarnessBindingResourceKind `json:"kind"`
	ResourceID      string                     `json:"resource_id"`
	AccessMode      string                     `json:"access_mode"`
	ResourceVersion *int64                     `json:"resource_version,omitempty"`
	ResourceDigest  string                     `json:"resource_digest,omitempty"`
}

// HarnessBindingResolution is what ResolveHarnessBinding returns: the
// binding for one Task revision, its requirement coverage, its bound
// resources, the goals still unresolved, and the blocking reason when the
// revision cannot proceed. A non-empty BlockingReason means the revision is
// blocked; it is a resolution outcome, not a transport error.
type HarnessBindingResolution struct {
	Binding         HarnessBinding              `json:"binding"`
	Requirements    []HarnessBindingRequirement `json:"requirements"`
	Resources       []HarnessBindingResource    `json:"resources"`
	UnresolvedGoals []string                    `json:"unresolved_goals"`
	BlockingReason  string                      `json:"blocking_reason,omitempty"`
	EvidenceState   HarnessBindingEvidenceState `json:"evidence_state"`
}

func (r HarnessBindingResolution) Validate() error {
	if r.Binding.TaskID == "" || r.Binding.TaskRevision < 0 || r.Binding.ContractVersion < 1 ||
		r.Binding.PolicyVersion < 1 || r.Binding.AuthorizationVersion < 1 || len(r.Binding.BindingDigest) != 64 {
		return errors.New("harness binding resolution is invalid")
	}
	switch r.Binding.State {
	case HarnessBindingStatePending, HarnessBindingStateBound, HarnessBindingStateBlocked, HarnessBindingStateSuperseded:
	default:
		return errors.New("harness binding state is invalid")
	}
	switch r.EvidenceState {
	case HarnessBindingEvidencePending, HarnessBindingEvidenceCurrent, HarnessBindingEvidenceSuperseded:
	default:
		return errors.New("harness binding evidence state is invalid")
	}
	if r.Binding.State == HarnessBindingStateSuperseded && r.EvidenceState != HarnessBindingEvidenceSuperseded {
		return errors.New("superseded harness binding must report superseded evidence")
	}
	if r.Binding.State == HarnessBindingStateBound && r.BlockingReason != "" {
		return errors.New("bound harness binding cannot carry a blocking reason")
	}
	return nil
}

// HarnessBindingResolver resolves the per-revision binding for a Task: the
// bound requirements with their coverage, the bound resources with their
// accepted versions, and the blocking reason when any requirement is
// uncovered, any resource drifted, or the revision was superseded.
type HarnessBindingResolver interface {
	ResolveHarnessBinding(context.Context, string, int64) (HarnessBindingResolution, error)
}
