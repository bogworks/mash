package main

import (
	"encoding/json"
	"fmt"

	"github.com/bogworks/mash/internal/release"
)

// asPublished makes --assets judge a release that is already published with the toolchain and asset set x declares,
// not this checkout's: releases differ in both (0.6.4 carries darwin amd64 and was built with another Go). A draft is
// the candidate being made and keeps this checkout's. A release that cannot be read here keeps them too and counts as
// not published: the gate's "the release exists" step reports one that still cannot be read, and if its later read says
// published, the gate does not decide. restore is never nil.
func asPublished(o Options, x, tag string) (restore func(), published bool, err error) {
	restore = func() {}
	b, err := gh(o, "release", "view", tag, "--repo", o.GHRepo, "--json", "isDraft")
	if err != nil {
		return restore, false, nil
	}
	var v struct {
		IsDraft *bool `json:"isDraft"`
	}
	if json.Unmarshal(b, &v) != nil || v.IsDraft == nil || *v.IsDraft {
		return restore, false, nil
	}
	var src [2][]byte
	for i, path := range []string{"internal/release/build.go", "internal/release/checks.go"} {
		if src[i], err = gitBytes(o.Repo, "show", x+":"+path); err != nil {
			return restore, true, err
		}
	}
	r, err := release.AsReleased(src[0], src[1])
	if err != nil {
		return restore, true, fmt.Errorf("internal/release at %s: %w", x, err)
	}
	return r, true, nil
}
