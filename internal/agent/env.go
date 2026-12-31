package agent

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
)

// EnvSpec describes the complete environment of a child process. Nothing from
// the host environment reaches the child unless it is named in Inherit.
type EnvSpec struct {
	Path    string            // PATH for the child (required)
	Home    string            // HOME for the child, normally an isolated directory (required)
	Inherit []string          // exact host variable names to forward; each must be set
	Set     map[string]string // explicit values
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// BuildEnv builds a child environment from an empty one. A variable listed in
// Inherit that is missing on the host is an error, not a silent omission.
func BuildEnv(spec EnvSpec) ([]string, error) {
	if spec.Path == "" {
		return nil, errors.New("env: PATH is required")
	}
	if spec.Home == "" {
		return nil, errors.New("env: HOME is required")
	}
	vars := map[string]string{"PATH": spec.Path, "HOME": spec.Home}
	add := func(name, value string) error {
		if !envName.MatchString(name) {
			return fmt.Errorf("env: invalid variable name %q", name)
		}
		if _, dup := vars[name]; dup {
			return fmt.Errorf("env: %s is specified more than once", name)
		}
		vars[name] = value
		return nil
	}
	for _, name := range spec.Inherit {
		value, ok := os.LookupEnv(name)
		if !ok || value == "" {
			return nil, fmt.Errorf("env: required variable %s is not set", name)
		}
		if err := add(name, value); err != nil {
			return nil, err
		}
	}
	for name, value := range spec.Set {
		if err := add(name, value); err != nil {
			return nil, err
		}
	}
	env := make([]string, 0, len(vars))
	for name, value := range vars {
		env = append(env, name+"="+value)
	}
	slices.Sort(env)
	return env, nil
}
