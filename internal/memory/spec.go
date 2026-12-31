package memory

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/slighter12/synklor/internal/config"
)

// Mode selects how far a run goes.
type Mode string

const (
	ModeReview    Mode = "review"    // Stage A only
	ModeImplement Mode = "implement" // Stage A, then Stage B
)

// Spec is the first memory layer: the contract of a run. It is immutable once a
// human has approved it at Checkpoint 1.
type Spec struct {
	RunID              string              `json:"run_id"`
	Goal               string              `json:"goal"`
	Mode               Mode                `json:"mode"`
	Roles              map[string][]string `json:"roles"` // role -> backend fallback chain
	Harness            config.HarnessFlags `json:"harness"`
	AcceptanceCriteria []string            `json:"acceptance_criteria"`
	ProtectedPaths     []string            `json:"protected_paths"`
	ReleasedPaths      []string            `json:"released_paths,omitempty"` // protected files a human opened for this run
	AllowRepoContext   bool                `json:"allow_repo_context"`
}

// Validate reports the first missing or invalid field.
func (s Spec) Validate() error {
	switch {
	case s.RunID == "":
		return errors.New("spec: run_id is required")
	case strings.TrimSpace(s.Goal) == "":
		return errors.New("spec: goal is required")
	case s.Mode != ModeReview && s.Mode != ModeImplement:
		return fmt.Errorf("spec: mode must be %q or %q, got %q", ModeReview, ModeImplement, s.Mode)
	case len(s.Roles) == 0:
		return errors.New("spec: roles are required")
	case len(s.AcceptanceCriteria) == 0:
		return errors.New("spec: at least one acceptance criterion is required")
	}
	return nil
}

// ErrSpecLocked is returned when writing a spec that was already approved.
var ErrSpecLocked = errors.New("spec.json is locked")

const (
	specFile = "spec.json"
	sealFile = "spec.sha256"
)

// SaveSpec writes the draft spec of a run. It fails once the spec is locked.
func SaveSpec(runDir string, s Spec) error {
	locked, err := SpecLocked(runDir)
	if err != nil {
		return err
	}
	if locked {
		return ErrSpecLocked
	}
	if err := s.Validate(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(filepath.Join(runDir, specFile), append(data, '\n'), 0o644)
}

// SpecLocked reports whether LockSpec has run.
func SpecLocked(runDir string) (bool, error) {
	_, err := os.Stat(filepath.Join(runDir, sealFile))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// LockSpec validates the spec as it is on disk, which a human may have edited,
// makes it read-only and records its digest.
func LockSpec(runDir string) (Spec, error) {
	locked, err := SpecLocked(runDir)
	if err != nil {
		return Spec{}, err
	}
	if locked {
		return Spec{}, ErrSpecLocked
	}
	s, data, err := readSpec(runDir)
	if err != nil {
		return Spec{}, err
	}
	if err := os.Chmod(filepath.Join(runDir, specFile), 0o444); err != nil {
		return Spec{}, err
	}
	return s, WriteFileAtomic(filepath.Join(runDir, sealFile), []byte(digest(data)+"\n"), 0o444)
}

// LoadSpec reads the spec. For a locked spec it also verifies the digest, so a
// later edit is an error instead of a silent change of contract.
func LoadSpec(runDir string) (Spec, error) {
	s, data, err := readSpec(runDir)
	if err != nil {
		return Spec{}, err
	}
	seal, err := os.ReadFile(filepath.Join(runDir, sealFile))
	if errors.Is(err, fs.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return Spec{}, err
	}
	if strings.TrimSpace(string(seal)) != digest(data) {
		return Spec{}, errors.New("spec.json was modified after it was locked")
	}
	return s, nil
}

func readSpec(runDir string) (Spec, []byte, error) {
	data, err := os.ReadFile(filepath.Join(runDir, specFile))
	if err != nil {
		return Spec{}, nil, err
	}
	var s Spec
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&s); err != nil {
		return Spec{}, nil, fmt.Errorf("spec.json: %w", err)
	}
	return s, data, s.Validate()
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
