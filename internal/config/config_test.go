package config

import (
	"os"
	"strings"
	"testing"
)

func TestExampleIsValidAndNothingIsImplied(t *testing.T) {
	data, err := os.ReadFile("../../docs/config.example.json")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Parse(data); err != nil {
		t.Fatalf("the documented example is invalid: %v", err)
	}
	good := string(data)
	for name, edit := range map[string][2]string{
		"missing harness flag":  {`"council": true, `, ``},
		"missing harness":       {`"harness": { "council": true, "middleware": true, "active_context": true },`, ``},
		"unknown harness flag":  {`"council": true`, `"council": true, "extra": true`},
		"unknown field":         {`"max_rounds": 6`, `"max_rounds": 6, "max_round": 7`},
		"missing limit":         {`"max_diff_lines": 1200,`, ``},
		"missing backoff":       {`"active_context_bytes": 8000,` + "\n    " + `"backoff_seconds": [2, 10, 30]`, `"active_context_bytes": 8000`},
		"negative backoff":      {`[2, 10, 30]`, `[-1]`},
		"missing role":          {`"critic": ["claude-api", "claude-code"]`, `"critic": []`},
		"unknown role":          {`"critic":`, `"judge": ["pi"], "critic":`},
		"unknown backend":       {`"planner": ["claude-api"`, `"planner": ["nope"`},
		"backend listed twice":  {`"planner": ["claude-api", "pi"]`, `"planner": ["pi", "pi"]`},
		"duplicate reviewer":    {`"name": "security"`, `"name": "correctness"`},
		"reviewer without goal": {`"focus": "untrusted input, injection, secrets and permissions"`, `"focus": ""`},
		"trailing data": {`{
  "backends"`, `{} {
  "backends"`},
	} {
		bad := strings.Replace(good, edit[0], edit[1], 1)
		if bad == good {
			t.Errorf("%s: the edit does not match", name)
		}
		if _, err := Parse([]byte(bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, _, err := Load(""); err == nil || !strings.Contains(err.Error(), EnvConfig) {
		t.Errorf("no configuration file: %v", err)
	}
}
