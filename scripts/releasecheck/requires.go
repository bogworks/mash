package main

import (
	"errors"
	"fmt"
	"strings"
)

// requirement is one line of a release's docs requirements file: the file must hold the phrase at the candidate.
type requirement struct {
	File, Phrase, Why string
	Line              int
}

// requiresPath is where a release records the documentation it requires.
func requiresPath(version string) string { return "docs/release-notes/" + version + ".requires" }

// parseRequires reads `<file> | <phrase> | <why>` lines; blank lines and lines starting with # are ignored.
func parseRequires(text string) ([]requirement, error) {
	var reqs []requirement
	var errs []error
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "|")
		if len(parts) != 3 {
			errs = append(errs, fmt.Errorf("line %d: want `<file> | <phrase> | <why>`", i+1))
			continue
		}
		r := requirement{strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2]), i + 1}
		if r.File == "" || r.Phrase == "" || r.Why == "" {
			errs = append(errs, fmt.Errorf("line %d: file, phrase and why must each be non-empty", i+1))
			continue
		}
		reqs = append(reqs, r)
	}
	return reqs, errors.Join(errs...)
}

// docsRequiredName is the step's name: it says so when the release records no requirements.
func docsRequiredName(o Options, x string) string {
	if _, ok, err := fileAt(o.Repo, x, requiresPath(o.Version)); err == nil && !ok {
		return "docs requirements: none recorded for " + o.Version
	}
	return "the documentation the release requires is present"
}

// docsRequired holds the files at x to the release's requirements file, read at x. No file: nothing to check.
func docsRequired(o Options, x string) error {
	path := requiresPath(o.Version)
	text, ok, err := fileAt(o.Repo, x, path)
	if err != nil || !ok {
		return err
	}
	reqs, err := parseRequires(text)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	var errs []error
	for _, r := range reqs {
		body, has, err := fileAt(o.Repo, x, r.File)
		blob := true
		if err == nil && has {
			// git show of a directory lists its names, so only a regular file may be read.
			var entry string
			if entry, err = git(o.Repo, "ls-tree", x, "--", r.File); err == nil {
				blob = strings.HasPrefix(entry, "100") && !strings.Contains(entry, "\n")
			}
		}
		switch {
		case err != nil:
			return err
		case !has:
			errs = append(errs, fmt.Errorf("%s is missing at the candidate (line %d, required for: %s)", r.File, r.Line, r.Why))
		case !blob:
			errs = append(errs, fmt.Errorf("%s is not a file at the candidate (line %d, required for: %s)", r.File, r.Line, r.Why))
		case !strings.Contains(body, r.Phrase):
			errs = append(errs, fmt.Errorf("%s does not contain %q (line %d, required for: %s)", r.File, r.Phrase, r.Line, r.Why))
		}
	}
	return errors.Join(errs...)
}
