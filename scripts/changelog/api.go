package main

import (
	"flag"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
)

// apiList is the list of the exported names of the public package, from the repository's root. A test of the package
// holds it to the code.
const apiList = "internal/mash/testdata/api.txt"

var codeSpanRE = regexp.MustCompile("`([^`\n]+)`")

func runCheckAPI(args []string, e env) int {
	const takes = "check-api takes FILE --prev TAG [--root r] (an empty TAG: there is no previous release)"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return usage(e, takes)
	}
	file := args[0]
	fs := flag.NewFlagSet("check-api", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	prev := fs.String("prev", "", "the tag of the previous release, vX.Y.Z; empty: none")
	root := fs.String("root", ".", "the tree to read, a git checkout that has the tag")
	given := false
	err := fs.Parse(args[1:])
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == "prev" })
	if err != nil || fs.NArg() != 0 || !given { // a forgotten --prev must not read as "no previous release"
		return usage(e, takes)
	}
	fail := func(err error) int {
		fmt.Fprintln(e.stderr, "changelog:", err)
		return 2
	}
	notes, err := os.ReadFile(file)
	if err != nil {
		return fail(err)
	}
	b, err := os.ReadFile(resolve(*root, apiList))
	if err != nil {
		return fail(fmt.Errorf("the list of exported names: %w", err))
	}
	now, err := apiNames(string(b))
	if err != nil {
		return fail(fmt.Errorf("%s: %w", apiList, err))
	}
	if len(now) == 0 {
		return fail(fmt.Errorf("%s lists no name", apiList))
	}
	before := map[string]string{}
	if *prev != "" {
		old, err := listAt(*root, *prev)
		if err != nil {
			return fail(err)
		}
		if before, err = apiNames(old); err != nil {
			return fail(fmt.Errorf("%s at %s: %w", apiList, *prev, err))
		}
	}
	named := map[string]bool{}
	for _, m := range codeSpanRE.FindAllStringSubmatch(string(notes), -1) {
		named[strings.TrimSuffix(strings.TrimPrefix(m[1], "mash."), "()")] = true
	}
	var missing []string
	for _, name := range slices.Sorted(maps.Keys(now)) {
		if before[name] != now[name] && !named[name] {
			what := "changed"
			if _, ok := before[name]; !ok {
				what = "added"
			}
			missing = append(missing, fmt.Sprintf("%s: the public name `%s` was %s and the notes do not name it", file, name, what))
		}
	}
	for _, m := range missing {
		fmt.Fprintln(e.stdout, m)
	}
	if len(missing) > 0 {
		return 1
	}
	return 0
}

// listAt is the list at the tag, empty when the tag's tree has none. A tag that is not there is an error.
func listAt(root, tag string) (string, error) {
	git := func(args ...string) (string, error) {
		out, err := exec.Command("git", append([]string{"-C", root}, args...)...).Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
		}
		return string(out), nil
	}
	ref := "refs/tags/" + tag
	found, err := git("ls-tree", "--name-only", ref, "--", apiList)
	if err != nil || found == "" {
		return "", err
	}
	return git("show", ref+":./"+apiList)
}

// apiNames is each exported name of the list with its lines: N for a package-level name, T.N for a field or a method.
// A line that embeds a type belongs to the type that embeds it.
func apiNames(list string) (map[string]string, error) {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(list, "\r\n", "\n")), "\n")
	slices.Sort(lines) // the order of the lines means nothing
	names := map[string]string{}
	for _, line := range lines {
		if line == "" {
			continue
		}
		name := apiName(line)
		if name == "" {
			return nil, fmt.Errorf("cannot read the line %q", line)
		}
		names[name] += line + "\n"
	}
	return names, nil
}

var (
	apiDeclRE   = regexp.MustCompile(`^(?:const|var|type|func) ([\pL_][\pL\pN_]*)`)
	apiMethodRE = regexp.MustCompile(`^func \(\*?([\pL_][\pL\pN_]*)(?:\[[^)]*\])?\) ([\pL_][\pL\pN_]*)`)
	apiMemberRE = regexp.MustCompile(`^(?:field|method) ([\pL_][\pL\pN_]*)(?:\.([\pL_][\pL\pN_]*)| embeds )`)
)

func apiName(line string) string {
	for _, re := range []*regexp.Regexp{apiMethodRE, apiMemberRE, apiDeclRE} {
		if m := re.FindStringSubmatch(line); m != nil {
			if len(m) == 3 && m[2] != "" {
				return m[1] + "." + m[2]
			}
			return m[1]
		}
	}
	return ""
}
