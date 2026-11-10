package cli

import (
	"fmt"
	"slices"
	"strings"
)

// flagSpec describes one option of a subcommand.
type flagSpec struct {
	name    string
	value   bool     // takes a value
	choices []string // allowed values, when restricted
}

type parsed struct {
	flags      map[string]string
	positional []string
}

func (p parsed) has(name string) bool   { _, ok := p.flags[name]; return ok }
func (p parsed) get(name string) string { return p.flags[name] }

// parseArgs accepts options before, after or between positionals, as
// `--name value` or `--name=value`.
func parseArgs(args []string, specs []flagSpec) (parsed, error) {
	p := parsed{flags: map[string]string{}}
	find := func(name string) *flagSpec {
		for i := range specs {
			if specs[i].name == name {
				return &specs[i]
			}
		}
		return nil
	}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			p.positional = append(p.positional, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(a, "--") || a == "--" {
			p.positional = append(p.positional, a)
			continue
		}
		name, val, hasVal := strings.Cut(a[2:], "=")
		spec := find(name)
		if spec == nil {
			return p, usageError{fmt.Sprintf("unknown option --%s", name)}
		}
		if !spec.value {
			if hasVal {
				return p, usageError{fmt.Sprintf("--%s takes no value", name)}
			}
			p.flags[name] = "true"
			continue
		}
		if !hasVal {
			if i+1 >= len(args) {
				return p, usageError{fmt.Sprintf("--%s needs a value", name)}
			}
			i++
			val = args[i]
		}
		if spec.choices != nil && !slices.Contains(spec.choices, val) {
			return p, usageError{fmt.Sprintf("--%s must be one of %s", name, strings.Join(spec.choices, ", "))}
		}
		p.flags[name] = val
	}
	return p, nil
}

type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }
