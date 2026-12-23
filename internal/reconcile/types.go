package reconcile

import (
	"github.com/dovocode/workstation/internal/ir"
	"github.com/dovocode/workstation/internal/persistence"
)

// ActionType enumerates reconciliation operations.
type ActionType string

const (
	ActionCreate ActionType = "create"
	ActionUpdate ActionType = "update"
	ActionAdopt  ActionType = "adopt"
	ActionRemove ActionType = "remove"
	ActionForget ActionType = "forget"
)

// Action is one planned or executed reconciliation step.
type Action struct {
	Type     ActionType
	ID       string
	Resource ir.Resource
	Previous *persistence.StateEntry
	Reason   string
}

// ApplyOptions controls plan execution preconditions while holding the run lock.
type ApplyOptions struct {
	NoRemove bool
	OnlyIDs  map[string]bool
	Validate func(actions []Action) error
}

// BuildOptions controls end-to-end build/upgrade orchestration.
type BuildOptions struct {
	Frozen     bool
	NoRemove   bool
	RefreshAll bool
	RefreshIDs []string
	OnAction   func(Action)
	OnProgress func(string)
}
