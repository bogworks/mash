package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestFeaturesPrecedenceAndSource(t *testing.T) {
	file := `{"features":["events"]}`
	c, err := loadPresence(t, file, nil)
	if err != nil || len(c.Features.On) != 1 || c.Features.On[0].Source != "config.json" {
		t.Fatalf("%+v %v", c.Features, err)
	}
	c, err = loadPresence(t, file, map[string]string{"MASH_FEATURES": "events"})
	if err != nil || c.Features.On[0].Source != "MASH_FEATURES" {
		t.Fatalf("%+v %v", c.Features, err)
	}
	c, err = loadPresence(t, file, map[string]string{"MASH_FEATURES": "events", FeatureFlagKey: "events"})
	if err != nil || c.Features.On[0].Source != "flag:--feature" {
		t.Fatalf("%+v %v", c.Features, err)
	}
	// an explicitly empty variable counts as not set
	c, err = loadPresence(t, file, map[string]string{"MASH_FEATURES": ""})
	if err != nil || c.Features.On[0].Source != "config.json" {
		t.Fatalf("%+v %v", c.Features, err)
	}
	c, err = loadPresence(t, "", nil)
	if err != nil || len(c.Features.On) != 0 || c.Features.Has("events") {
		t.Fatalf("%+v %v", c.Features, err)
	}
}

func TestFeaturesUnknownNameIsNotAnError(t *testing.T) {
	c, err := loadPresence(t, `{"features":["events","foo"]}`, nil)
	if err != nil || !c.Features.Has("events") || !reflect.DeepEqual(c.Features.Unknown, []string{"foo"}) {
		t.Fatalf("%+v %v", c.Features, err)
	}
}

func TestFeaturesBadFileTypeIsAConfigError(t *testing.T) {
	for _, body := range []string{`{"features":"events"}`, `{"features":5}`, `{"features":[1]}`, `{"features":{"events":true}}`} {
		_, err := loadPresence(t, body, nil)
		if err == nil || !strings.Contains(err.Error(), `config.json "features"`) {
			t.Errorf("%s: %v", body, err)
		}
	}
	if _, err := loadPresence(t, `{"features":null}`, nil); err != nil {
		t.Errorf("null is not set: %v", err)
	}
}
