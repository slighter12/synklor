package memory

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"time"
)

// AuditRecord is one executed tool call. Hash covers the row including PrevHash,
// so editing, removing or reordering earlier rows breaks the chain.
type AuditRecord struct {
	Seq          int       `json:"seq"`
	Timestamp    time.Time `json:"timestamp"`
	Round        int       `json:"round"`
	Agent        string    `json:"agent"`
	Tool         string    `json:"tool"`
	ArgsSHA256   string    `json:"args_sha256"`
	ExitCode     int       `json:"exit_code"`
	Error        string    `json:"error,omitempty"`
	ChangedFiles []string  `json:"changed_files,omitempty"`
	PrevHash     string    `json:"prev_hash"`
	Hash         string    `json:"hash"`
}

func (r AuditRecord) computeHash() (string, error) {
	r.Hash = ""
	b, err := json.Marshal(r)
	return digest(b), err
}

// Audit is the hash-chained tool log. Only the Go engine writes it.
type Audit struct{ path string }

// OpenAudit returns the tool audit log of a run.
func OpenAudit(runDir string) *Audit {
	return &Audit{path: filepath.Join(runDir, "tool-audit.jsonl")}
}

// Append records one tool call; args are stored as a digest only.
func (a *Audit) Append(r AuditRecord, args []byte) error {
	if r.Agent == "" || r.Tool == "" {
		return errors.New("audit: agent and tool are required")
	}
	return appendRow(a.path, func(last []byte) (any, error) {
		r.Seq, r.PrevHash = 1, ""
		if last != nil {
			var prev AuditRecord
			if err := json.Unmarshal(last, &prev); err != nil {
				return nil, fmt.Errorf("audit: last row: %w", err)
			}
			r.Seq, r.PrevHash = prev.Seq+1, prev.Hash
		}
		r.Timestamp = time.Now().UTC()
		r.ArgsSHA256 = digest(args)
		var err error
		r.Hash, err = r.computeHash()
		return r, err
	})
}

// Verified returns all rows after checking the whole hash chain.
func (a *Audit) Verified() ([]AuditRecord, error) {
	rows, err := readRows[AuditRecord](a.path)
	if err != nil {
		return nil, err
	}
	prev := ""
	for i, r := range rows {
		want, err := r.computeHash()
		if err != nil {
			return nil, err
		}
		if r.Seq != i+1 || r.PrevHash != prev || r.Hash != want {
			return nil, fmt.Errorf("audit: hash chain broken at row %d", i+1)
		}
		prev = r.Hash
	}
	return rows, nil
}
