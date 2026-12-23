// Package features is the experimental features switch: a small, generic list of names that are on, and where each was
// set. A feature changes nothing by being on until some code asks Set.Has; the names mash knows are Known.
package features

import (
	"github.com/bogworks/mash/internal/echo"
	"slices"
	"sort"
	"strings"
)

// Known is every feature name mash knows. A name outside it is reported and dropped.
var Known = []string{"events"}

// Unlisted is the part of Known that the unknown-name warning does not list: a feature that is on only for someone who was
// told its name, and that no help, specification or warning names until it is released. "policy" is added to Known and
// to Unlisted only in a build with the policy tag (ADR 0231); a release does not know the name.
var Unlisted []string

// The sources a feature can come from, highest precedence first.
const (
	SourceFlag = "flag:--feature"
	SourceEnv  = "MASH_FEATURES"
	SourceFile = "config.json"
)

// On is one feature that is on and where it was set. It is the object `mash status` and `mash version` list.
type On struct {
	Name   string `json:"name"`
	Source string `json:"source"`
}

// Set is the features that are on, in sorted order, and the unknown names that were given and dropped.
type Set struct {
	On      []On
	Unknown []string
}

// Has reports whether the named feature is on.
func (s Set) Has(name string) bool {
	for _, o := range s.On {
		if o.Name == name {
			return true
		}
	}
	return false
}

// Resolve picks the highest-precedence source that sets anything (the --feature flags, then MASH_FEATURES, then the
// config.json list) and takes the whole list from it: lists are not merged. envValue is a comma list. Names are
// trimmed, empty entries are ignored (so an empty source counts as not set) and duplicates collapse. An unknown name
// is dropped and listed in Unknown, once, in the order it was first given.
func Resolve(flagValues []string, envValue string, fileValue []string) Set {
	sources := []struct {
		name  string
		names []string
	}{
		{SourceFlag, flagValues},
		{SourceEnv, strings.Split(envValue, ",")},
		{SourceFile, fileValue},
	}
	for _, src := range sources {
		names := clean(src.names)
		if len(names) == 0 {
			continue
		}
		var s Set
		for _, n := range names {
			if slices.Contains(Known, n) {
				s.On = append(s.On, On{Name: n, Source: src.name})
			} else {
				s.Unknown = append(s.Unknown, n)
			}
		}
		sort.Slice(s.On, func(i, j int) bool { return s.On[i].Name < s.On[j].Name })
		return s
	}
	return Set{}
}

// clean trims the names, drops empty ones and collapses duplicates, keeping the first appearance's order.
func clean(in []string) []string {
	var out []string
	for _, n := range in {
		n = strings.TrimSpace(n)
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// Text is what status and version print for the features that are on: "features: events (MASH_FEATURES)", with several
// separated by ", "; "" when none is on.
func Text(on []On) string {
	if len(on) == 0 {
		return ""
	}
	parts := make([]string, len(on))
	for i, o := range on {
		parts[i] = o.Name + " (" + o.Source + ")"
	}
	return "features: " + strings.Join(parts, ", ")
}

// Warning is the standard-error line for an unknown name.
func Warning(name string) string {
	return "warning: unknown feature " + echo.Quote(name) + "; known: " + strings.Join(listed(), ", ")
}

// listed is Known without Unlisted.
func listed() []string {
	var out []string
	for _, n := range Known {
		if !slices.Contains(Unlisted, n) {
			out = append(out, n)
		}
	}
	return out
}
