package app

import (
	"errors"
	"fmt"

	"github.com/IbiliAze/storelet/internal/domain"
)

// Action is something a rule can allow.
type Action string

const (
	Read   Action = "read"
	Write  Action = "write"
	Delete Action = "delete"
	List   Action = "list"
)

// RuleSpec is one rule as the config writes it.
type RuleSpec struct {
	Client  string
	Bucket  string
	Prefix  string // "" for the whole bucket, or a folder such as "u/"
	Actions []string
}

// Rule is one compiled rule.
type Rule struct {
	prefix  domain.Prefix
	actions map[Action]bool
}

// Policy is who may do what: client, then bucket, then rules. What no rule
// allows is denied.
type Policy map[string]map[string][]Rule

// NewPolicy compiles the config's rules. A rule that names a bucket or action
// that does not exist is refused, so a typo stops the boot instead of quietly
// denying somebody.
func NewPolicy(specs []RuleSpec, buckets []Bucket) (Policy, error) {
	known := map[string]bool{}
	for _, b := range buckets {
		known[b.Name.String()] = true
	}

	p := Policy{}
	var errs []error
	for _, spec := range specs {
		if spec.Client == "" {
			errs = append(errs, errors.New("a rule has no client"))
			continue
		}
		rule, mistakes := compile(spec, known)
		for _, err := range mistakes {
			errs = append(errs, fmt.Errorf("client %q: %w", spec.Client, err))
		}
		if p[spec.Client] == nil {
			p[spec.Client] = map[string][]Rule{}
		}
		p[spec.Client][spec.Bucket] = append(p[spec.Client][spec.Bucket], rule)
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	return p, nil
}

func compile(spec RuleSpec, known map[string]bool) (rule Rule, mistakes []error) {
	if !known[spec.Bucket] {
		mistakes = append(mistakes, fmt.Errorf("there is no bucket %q", spec.Bucket))
	}
	prefix, err := domain.ParsePrefix(spec.Prefix)
	if err != nil {
		mistakes = append(mistakes, err)
	} else if !prefix.IsFolder() {
		mistakes = append(mistakes, fmt.Errorf("prefix %q must end with a slash: %q", spec.Prefix, spec.Prefix+"/"))
	}
	if len(spec.Actions) == 0 {
		mistakes = append(mistakes, fmt.Errorf("the rule for bucket %q has no actions", spec.Bucket))
	}
	rule = Rule{prefix: prefix, actions: map[Action]bool{}}
	for _, a := range spec.Actions {
		switch action := Action(a); action {
		case Read, Write, Delete, List:
			rule.actions[action] = true
		default:
			mistakes = append(mistakes, fmt.Errorf("unknown action %q; use read, write, delete or list", a))
		}
	}
	return rule, mistakes
}

func (p Policy) rules(client, bucket string) []Rule { return p[client][bucket] }
