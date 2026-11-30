package main

import (
	"os"
	"strings"
	"testing"
)

func TestParseRequires(t *testing.T) {
	reqs, err := parseRequires("# c\n\na.md | x y | why one\n  b.md|z|why two  \n")
	if err != nil || len(reqs) != 2 {
		t.Fatalf("got %v, %v", reqs, err)
	}
	if reqs[1].File != "b.md" || reqs[1].Phrase != "z" || reqs[1].Why != "why two" || reqs[1].Line != 4 {
		t.Fatalf("got %+v", reqs[1])
	}
	for _, bad := range []string{"a | b\n", "a | b | c | d\n", "a | b |  \n", " | b | c\n"} {
		_, err := parseRequires("# ok\n" + bad)
		if err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%q: want a line 2 error, got %v", bad, err)
		}
	}
}

func TestParseRequires_example(t *testing.T) {
	b, err := os.ReadFile("testdata/requires-example.requires")
	if err != nil {
		t.Fatal(err)
	}
	reqs, err := parseRequires(string(b))
	if err != nil || len(reqs) != 3 {
		t.Fatalf("got %v, %v", reqs, err)
	}
}

func TestDocsRequired(t *testing.T) {
	o := func(repo string) Options { return Options{Repo: repo, Version: "1.2.3"} }
	manifest := "docs/a.md | Upgrading | notes\ndocs/b.md | Backups | ops\n"
	t.Run("present passes", func(t *testing.T) {
		repo := walkRepo(t)
		x := walkCommit(t, repo, map[string]string{requiresPath("1.2.3"): manifest, "docs/a.md": "## Upgrading\n", "docs/b.md": "Backups\n"}, "c")
		if err := docsRequired(o(repo), x); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("file missing", func(t *testing.T) {
		repo := walkRepo(t)
		x := walkCommit(t, repo, map[string]string{requiresPath("1.2.3"): manifest, "docs/a.md": "Upgrading\n"}, "c")
		err := docsRequired(o(repo), x)
		if err == nil || !strings.Contains(err.Error(), "docs/b.md is missing") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("phrase missing names file and phrase, all joined", func(t *testing.T) {
		repo := walkRepo(t)
		x := walkCommit(t, repo, map[string]string{requiresPath("1.2.3"): manifest, "docs/a.md": "upgrading\n", "docs/b.md": "x\n"}, "c")
		err := docsRequired(o(repo), x)
		if err == nil {
			t.Fatal("want an error")
		}
		for _, w := range []string{"docs/a.md", `"Upgrading"`, "docs/b.md", `"Backups"`} {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%q not in %v", w, err)
			}
		}
	})
	t.Run("directory is not a file", func(t *testing.T) {
		repo := walkRepo(t)
		x := walkCommit(t, repo, map[string]string{requiresPath("1.2.3"): "docs/dir | child-name.md | why\n", "docs/dir/child-name.md": "x\n"}, "c")
		err := docsRequired(o(repo), x)
		if err == nil || !strings.Contains(err.Error(), "docs/dir is not a file") {
			t.Fatalf("got %v", err)
		}
		x = walkCommit(t, repo, map[string]string{requiresPath("1.2.3"): "docs/dir/child-name.md | x | why\n", "docs/dir/child-name.md": "x\n"}, "c2")
		if err := docsRequired(o(repo), x); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("malformed line is refused", func(t *testing.T) {
		repo := walkRepo(t)
		x := walkCommit(t, repo, map[string]string{requiresPath("1.2.3"): "\nbroken\n"}, "c")
		if err := docsRequired(o(repo), x); err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("no manifest is nil", func(t *testing.T) {
		repo := walkRepo(t)
		x := walkCommit(t, repo, map[string]string{"docs/a.md": "x\n"}, "c")
		if err := docsRequired(o(repo), x); err != nil {
			t.Fatal(err)
		}
		if n := docsRequiredName(o(repo), x); !strings.Contains(n, "none recorded for 1.2.3") {
			t.Fatalf("name %q", n)
		}
	})
	t.Run("read at X, not the working tree", func(t *testing.T) {
		repo := walkRepo(t)
		x := walkCommit(t, repo, map[string]string{requiresPath("1.2.3"): "docs/a.md | Upgrading | n\n", "docs/a.md": "Upgrading\n"}, "c")
		write(t, repo, "docs/a.md", "nothing\n")
		write(t, repo, requiresPath("1.2.3"), "docs/a.md | Zzz | n\n")
		if err := docsRequired(o(repo), x); err != nil {
			t.Fatal(err)
		}
	})
}
