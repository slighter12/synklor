package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"github.com/slighter12/synklor/internal/memory"
)

// SessionEnv names the variable that tells `synklor tool` which session to serve.
const SessionEnv = "SYNKLOR_TOOL_SESSION"

// SaveSession stores s for a bridge process and clears any earlier outcome.
func SaveSession(path string, s Session) error {
	if err := os.Remove(outcomePath(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	return memory.WriteFileAtomic(path, data, 0o600)
}

func outcomePath(sessionPath string) string { return sessionPath + ".outcome" }

// LoadOutcome reads how a bridged session ended; it is empty if it has not.
func LoadOutcome(sessionPath string) (Outcome, error) {
	var o Outcome
	data, err := os.ReadFile(outcomePath(sessionPath))
	if errors.Is(err, fs.ErrNotExist) {
		return o, nil
	}
	if err != nil {
		return o, err
	}
	return o, json.Unmarshal(data, &o)
}

// ServeCall executes one tool call for an external agent: the arguments come as
// JSON on in, the Reply goes as JSON to out.
func ServeCall(sessionPath, name string, in io.Reader, out io.Writer) (err error) {
	if sessionPath == "" {
		return fmt.Errorf("%s is not set", SessionEnv)
	}
	data, err := os.ReadFile(sessionPath)
	if err != nil {
		return err
	}
	var s Session
	if err := json.Unmarshal(data, &s); err != nil {
		return fmt.Errorf("session: %w", err)
	}
	args, err := io.ReadAll(in)
	if err != nil {
		return err
	}
	t, err := Open(s)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, t.Close()) }()
	if t.outcome, err = LoadOutcome(sessionPath); err != nil {
		return err
	}
	ended := t.outcome.Done()
	reply, err := t.Call(name, args)
	if err != nil {
		return err
	}
	if t.outcome.Done() && !ended {
		data, err := json.Marshal(t.outcome)
		if err != nil {
			return err
		}
		if err := memory.WriteFileAtomic(outcomePath(sessionPath), data, 0o600); err != nil {
			return err
		}
	}
	return json.NewEncoder(out).Encode(reply)
}
