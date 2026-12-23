package config

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

const envPrefix = "STORELET_"

// These belong to the command line and not to the server.
var clientVars = []string{"STORELET_URL", "STORELET_API_KEY", "STORELET_CONFIG"}

// fromKubernetes matches what a pod is given for each Service near it. For one
// called storelet that is STORELET_SERVICE_HOST, STORELET_PORT=tcp://… and more,
// and whoever wrote the config has no hand in it.
var fromKubernetes = regexp.MustCompile(`^STORELET_([A-Z0-9_]+_)?(SERVICE_HOST=|SERVICE_PORT(_[A-Z0-9_]+)?=|PORT=[a-z]+://|PORT_[0-9]+_[A-Z]+(_PROTO|_PORT|_ADDR)?=)`)

// Load reads the file at path, then the environment (as os.Environ gives it),
// then flags, by the setting's name.
//
// A variable's name is its setting's path in capitals, with two underscores
// for each step down: STORELET_BACKENDS__MAIN__BUCKET is backends.main.bucket.
func Load(path string, environ []string, flags map[string]string) (Config, error) {
	raw, err := os.ReadFile(path) //nolint:gosec // whoever starts storelet says where its config is
	if err != nil {
		return Config{}, fmt.Errorf("config: %w", err)
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return Config{}, fmt.Errorf("config: %s: %w", path, err)
	}
	if loops(&doc, map[*yaml.Node]bool{}) {
		return Config{}, fmt.Errorf("config: %s: an anchor contains itself", path)
	}
	root := &yaml.Node{Kind: yaml.MappingNode}
	if len(doc.Content) > 0 {
		root = doc.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return Config{}, fmt.Errorf("config: %s: it must be settings, one `name: value` to a line", path)
	}

	var errs []error
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		setting, ours := strings.CutPrefix(name, envPrefix)
		if !ours || slices.Contains(clientVars, name) || fromKubernetes.MatchString(kv) {
			continue
		}
		if err := set(root, strings.Split(strings.ToLower(setting), "__"), value, name); err != nil {
			errs = append(errs, err)
		}
	}
	for setting, value := range flags {
		if err := set(root, strings.Split(setting, "."), value, "--"+setting); err != nil {
			errs = append(errs, err)
		}
	}

	c := defaults()
	if err := errors.Join(append(errs, decode(root, &c, ""))...); err != nil {
		return Config{}, fmt.Errorf("config: %s:\n%w", path, err)
	}
	if err := c.validate(); err != nil {
		return Config{}, fmt.Errorf("config: %s:\n%w", path, err)
	}
	return c, nil
}

// loops reports whether following the tree and its aliases could go on for ever.
// open holds true for the nodes being looked into, and false for those done.
func loops(n *yaml.Node, open map[*yaml.Node]bool) bool {
	if inside, seen := open[n]; seen {
		return inside
	}
	open[n] = true
	defer func() { open[n] = false }()
	if n.Alias != nil && loops(n.Alias, open) {
		return true
	}
	return slices.ContainsFunc(n.Content, func(c *yaml.Node) bool { return loops(c, open) })
}

// set puts one value into the tree. A setting that is not in the file has no
// line number, which is how decode knows a secret may be there. Where it came
// from is kept as a comment, for an error to name.
func set(root *yaml.Node, path []string, value, origin string) error {
	n := root
	for i, step := range path {
		last := i == len(path)-1
		next := child(n, step)
		if next == nil {
			next = &yaml.Node{Kind: yaml.MappingNode}
			n.Content = append(n.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: step, HeadComment: origin}, next)
		}
		if next.Kind == yaml.AliasNode { // change this one and not the others that share it
			*next = yaml.Node{Kind: next.Alias.Kind, Line: next.Line, Content: copies(next.Alias.Content)}
		}
		if last {
			*next = yaml.Node{Kind: yaml.ScalarNode, Value: value, HeadComment: origin}
		} else if next.Kind != yaml.MappingNode {
			return notAGroup(origin, strings.Join(path[:i+1], "."))
		}
		n = next
	}
	return nil
}

func notAGroup(origin, setting string) error {
	return fmt.Errorf("%s: %s holds a value and not more settings", origin, setting)
}

func copies(nodes []*yaml.Node) []*yaml.Node {
	var out []*yaml.Node
	for _, n := range nodes {
		c := *n
		c.Content = copies(n.Content)
		out = append(out, &c)
	}
	return out
}

func child(n *yaml.Node, name string) *yaml.Node {
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == name {
			return n.Content[i+1]
		}
	}
	return nil
}

// Backend is one backend's settings. Only its kind is known here; the adapter
// for that kind knows the rest, and reads it with Decode.
type Backend struct {
	Kind string

	settings *yaml.Node
	path     string
}

func (b *Backend) UnmarshalYAML(n *yaml.Node) error {
	rest := &yaml.Node{Kind: yaml.MappingNode, Line: n.Line}
	for i := 0; i+1 < len(n.Content); i += 2 {
		if n.Content[i].Value == "kind" {
			b.Kind = n.Content[i+1].Value
			continue
		}
		rest.Content = append(rest.Content, n.Content[i], n.Content[i+1])
	}
	b.settings = rest
	return nil
}

// Decode reads the settings into the adapter's own struct, which may already
// hold defaults. Fields tagged `secret:"true"` are refused in the config file.
func (b Backend) Decode(into any) error { return decode(b.settings, into, b.path) }

// decode is yaml's own decoding with two checks before it: that every setting
// is one the struct has, and that no secret sits in the file.
func decode(n *yaml.Node, into any, path string) error {
	if err := errors.Join(check(n, reflect.TypeOf(into).Elem(), path)...); err != nil {
		return err
	}
	if err := n.Decode(into); err != nil {
		return located(path, err)
	}
	if c, ok := into.(*Config); ok {
		for name, b := range c.Backends {
			b.path = "backends." + name
			c.Backends[name] = b
		}
	}
	return nil
}

func located(path string, err error) error {
	if path == "" {
		return err
	}
	return fmt.Errorf("%s: %w", path, err)
}

var backendType = reflect.TypeFor[Backend]()

// check walks the tree beside the type it is to be read into. Shapes that do
// not match are left for yaml to report.
func check(n *yaml.Node, t reflect.Type, path string) []error {
	if n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	switch {
	case t == backendType:
		if n.Kind != yaml.MappingNode {
			return []error{fmt.Errorf("line %d: %s: it must be settings, starting with its kind", n.Line, path)}
		}
		if kind := child(n, "kind"); kind == nil || kind.Kind != yaml.ScalarNode || kind.Value == "" {
			return []error{fmt.Errorf("line %d: %s: it needs a kind, such as s3 or local", n.Line, path)}
		}
	case t.Kind() == reflect.Map && n.Kind == yaml.MappingNode:
		var errs []error
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, value := n.Content[i], n.Content[i+1]
			if t.Elem() == backendType && key.Line == 0 && child(value, "kind") == nil {
				errs = append(errs, fmt.Errorf("%s: there is no backend %q in the config", key.HeadComment, key.Value))
				continue
			}
			errs = append(errs, check(value, t.Elem(), join(path, key.Value))...)
		}
		return errs
	case t.Kind() == reflect.Slice && n.Kind == yaml.SequenceNode:
		var errs []error
		for i, item := range n.Content {
			errs = append(errs, check(item, t.Elem(), path+"["+strconv.Itoa(i)+"]")...)
		}
		return errs
	case t.Kind() == reflect.Struct && n.Kind == yaml.MappingNode:
		return checkStruct(n, t, path)
	}
	return nil
}

// noLine takes out what yaml says of a line, for a value that is on none.
var noLine = strings.NewReplacer("yaml: unmarshal errors:\n  ", "", "line 0: ", "")

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func checkStruct(n *yaml.Node, t reflect.Type, path string) []error {
	fields := map[string]reflect.StructField{}
	var names []string
	for f := range t.Fields() {
		name := f.Tag.Get("yaml")
		if name == "" || name == "-" { // for storelet itself, or for tests
			continue
		}
		fields[name] = f
		if f.Tag.Get("secret") != "" {
			name += "_file"
		}
		names = append(names, name)
	}

	var errs []error
	for i := 0; i+1 < len(n.Content); i += 2 {
		key, value := n.Content[i], n.Content[i+1]
		if key.Value == "<<" { // a YAML merge: more settings for this same struct
			errs = append(errs, check(value, t, path)...)
			continue
		}
		if f, ok := fields[key.Value]; ok {
			if f.Tag.Get("secret") != "" && key.Line > 0 {
				errs = append(errs, fmt.Errorf("line %d: %s is a secret and must not be in this file; set %s, or %s_file to a file that holds it",
					key.Line, join(path, key.Value), variable(path, key.Value), key.Value))
				continue
			}
			if key.Line == 0 && value.Kind == yaml.MappingNode && f.Type.Kind() != reflect.Map && f.Type.Kind() != reflect.Struct {
				errs = append(errs, notAGroup(key.HeadComment, join(path, key.Value)))
				continue
			}
			if value.HeadComment != "" && value.Line == 0 && value.Kind == yaml.ScalarNode {
				if err := value.Decode(reflect.New(f.Type).Interface()); err != nil {
					errs = append(errs, fmt.Errorf("%s: %s", value.HeadComment, noLine.Replace(err.Error())))
				}
				continue
			}
			errs = append(errs, check(value, f.Type, join(path, key.Value))...)
			continue
		}
		name, isFile := strings.CutSuffix(key.Value, "_file")
		if f, ok := fields[name]; isFile && ok && f.Tag.Get("secret") != "" {
			if err := readSecret(n, key, value, name); err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", join(path, key.Value), err))
			}
			continue
		}
		where := key.HeadComment
		if key.Line > 0 {
			where = "line " + strconv.Itoa(key.Line)
		}
		in := ""
		if path != "" {
			in = " in " + path
		}
		errs = append(errs, fmt.Errorf("%s: there is no setting %q%s; there is %s", where, key.Value, in, strings.Join(names, ", ")))
	}
	return errs
}

func variable(path, name string) string {
	return envPrefix + strings.ToUpper(strings.ReplaceAll(join(path, name), ".", "__"))
}

// readSecret turns name_file: <path> into name: <what the file holds>.
func readSecret(n, key, value *yaml.Node, name string) error {
	if child(n, name) != nil {
		return fmt.Errorf("set %s or %s_file, not both", name, name)
	}
	raw, err := os.ReadFile(value.Value)
	if err != nil {
		return err
	}
	key.Value, key.Line = name, 0 // from here on it did not come from this file
	*value = yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: strings.TrimRight(string(raw), "\r\n")}
	return nil
}
