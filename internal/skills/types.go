package skills

import "time"

// StepKind identifies one recorded or compiled user action inside a skill recipe.
type StepKind string

const (
	StepNavigate StepKind = "navigate"
	StepClick    StepKind = "click"
	StepFill     StepKind = "fill"
	StepSelect   StepKind = "select"
	StepPress    StepKind = "press"
	StepScroll   StepKind = "scroll"
	StepExec     StepKind = "exec"
	StepNote     StepKind = "note"
	StepVault    StepKind = "vault_fill"
)

// RecipeStep is a single structured, replayable step inside recipe.json.
type RecipeStep struct {
	Index          int      `json:"index"`
	Kind           StepKind `json:"kind"`
	URL            string   `json:"url,omitempty"`
	Role           string   `json:"role,omitempty"`
	Label          string   `json:"label,omitempty"`
	Selector       string   `json:"selector,omitempty"`
	Value          string   `json:"value,omitempty"`
	Key            string   `json:"key,omitempty"`
	Command        string   `json:"command,omitempty"`
	Note           string   `json:"note,omitempty"`
	SecretRedacted bool     `json:"secret_redacted,omitempty"`
	VaultDomain    string   `json:"vault_domain,omitempty"`
	VaultField     string   `json:"vault_field,omitempty"`
	KeyframeFile   string   `json:"keyframe_file,omitempty"`
	Timestamp      float64  `json:"t"`
}

// Skill is the canonical metadata + recipe + compiled SKILL.md for a learned or authored skill.
type Skill struct {
	Slug          string       `json:"slug"`
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	Triggers      []string     `json:"triggers,omitempty"`
	Inputs        []string     `json:"inputs,omitempty"`
	RequiresVault []string     `json:"requires_vault,omitempty"`
	Steps         []RecipeStep `json:"steps"`
	SkillMD       string       `json:"skill_md,omitempty"`
	Source        string       `json:"source"` // "teach", "manual", "imported"
	CreatedAt     time.Time    `json:"created_at"`
	UpdatedAt     time.Time    `json:"updated_at"`
}

// RawEvent is captured live from the viewer/CDP/shell during a "Teach a Skill" session.
type RawEvent struct {
	Kind        StepKind `json:"kind"`
	URL         string   `json:"url,omitempty"`
	Role        string   `json:"role,omitempty"`
	Label       string   `json:"label,omitempty"`
	Selector    string   `json:"selector,omitempty"`
	InputType   string   `json:"input_type,omitempty"`
	Value       string   `json:"value,omitempty"`
	Key         string   `json:"key,omitempty"`
	Command     string   `json:"command,omitempty"`
	Note        string   `json:"note,omitempty"`
	IsSensitive bool     `json:"is_sensitive,omitempty"`
	KeyframeJPG []byte   `json:"-"`
	Timestamp   float64  `json:"t,omitempty"`
}

// RecordingStatus summarizes an active or idle "Teach a Skill" session.
type RecordingStatus struct {
	Active       bool         `json:"active"`
	SessionID    string       `json:"session_id,omitempty"`
	StartedAt    time.Time    `json:"started_at,omitempty"`
	ElapsedSec   int          `json:"elapsed_sec"`
	StepCount    int          `json:"step_count"`
	PreviewSteps []RecipeStep `json:"preview_steps,omitempty"`
}
