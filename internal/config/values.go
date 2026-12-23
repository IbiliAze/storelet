package config

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Duration is a time with its unit, such as 30s, 5m or 24h. A bare number is
// refused: nobody can tell what it counts.
type Duration time.Duration

// D is the same as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	v, err := time.ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %q is not a time with a unit, such as 45s, 5m or 24h", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

// Size is a number of bytes, such as 5000000, 500KB or 10MiB.
type Size int64

var (
	sizeRe = regexp.MustCompile(`^([0-9]{1,18}) ?(B|KB|MB|GB|TB|KiB|MiB|GiB|TiB)?$`)
	units  = map[string]int64{
		"": 1, "B": 1, "KB": 1e3, "MB": 1e6, "GB": 1e9, "TB": 1e12,
		"KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30, "TiB": 1 << 40,
	}
)

func (s *Size) UnmarshalYAML(n *yaml.Node) error {
	if m := sizeRe.FindStringSubmatch(n.Value); m != nil {
		count, _ := strconv.ParseInt(m[1], 10, 64) // 18 digits always fit
		if unit := units[m[2]]; count <= math.MaxInt64/unit {
			*s = Size(count * unit)
			return nil
		}
	}
	return fmt.Errorf("line %d: %q is not a size, such as 5000000, 500KB or 10MiB", n.Line, n.Value)
}

// List is a list of words. In the environment and in secret files it is one
// text, with a comma or a new line between them.
type List []string

func (l *List) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return n.Decode((*[]string)(l))
	}
	*l = nil
	for _, word := range strings.FieldsFunc(n.Value, func(r rune) bool { return r == ',' || r == '\n' }) {
		if word = strings.TrimSpace(word); word != "" {
			*l = append(*l, word)
		}
	}
	return nil
}
