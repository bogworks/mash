package cmdcore

import (
	"reflect"
	"strings"
	"testing"
)

// A duplicate json name cannot be written as a literal struct without go vet objecting, so the type is built here.
func TestDuplicateJSONNamePanics(t *testing.T) {
	typ := reflect.StructOf([]reflect.StructField{
		{Name: "A", Type: reflect.TypeOf(""), Tag: `json:"same" flag:"--a"`},
		{Name: "B", Type: reflect.TypeOf(""), Tag: `json:"same" flag:"--b"`},
	})
	defer func() {
		msg, _ := recover().(string)
		if !strings.Contains(msg, ".B ") || !strings.Contains(msg, "json same") {
			t.Errorf("message %q", msg)
		}
	}()
	paramFields(typ)
}

// An empty argument is not the short name of a flag that has none, so the word after it is not taken as a value.
func TestJSONAsOptionAfterEmptyArgument(t *testing.T) {
	fields := []field{{flag: "--role", typ: reflect.TypeOf("")}}
	if !jsonAsOption(fields, []string{"", "--json=true"}) {
		t.Error(`jsonAsOption("", "--json=true") = false, want true`)
	}
}
