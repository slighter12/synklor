// Package config defines fallback chain configuration, harness flags, and
// SYNKLOR_* environment settings.
package config

// HarnessFlags switches the removable shell components on or off
// (Build to Delete).
type HarnessFlags struct {
	Council       bool `json:"council"`        // parallel multi-perspective review
	Middleware    bool `json:"middleware"`     // step-budget reminders inside the native loop
	ActiveContext bool `json:"active_context"` // active-context.md injection
}
