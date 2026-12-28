package mashdoor

import (
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// What the commands take through the door is a list (ADR 0308): a name added here is one more name taken from the core.
func TestWhatTheDoorOffers(t *testing.T) {
	core := reflect.TypeOf((*Core)(nil)).Elem()
	var methods []string
	for i := range core.NumMethod() {
		methods = append(methods, core.Method(i).Name)
	}
	want := []string{"Address", "AdoptLaunchInstance", "AnswersNotVerified", "AwaitTakeover", "ClientState", "Closed", "Delivery",
		"DiscoverRecipient", "Display", "InboxAfterBounded", "InboxBounds", "InboxStreamName", "KeyReplaced",
		"LeaseRollupWarning", "OwnLease", "Prompt", "ReadInbox", "ReadRef", "RecordHookState", "Refresh", "RefusedCounts",
		"Reply", "ReportCredentials", "Run", "SelfRegistered", "SendDetailed", "SetMCPSeen", "StartServiceAs",
		"StatusNotes", "StopService", "StoredScanRunning", "StoredScanSkipped", "TakeCredentials", "TakeoverPending",
		"Traffic", "Who", "WhoFresh"}
	if !slices.Equal(methods, want) {
		t.Errorf("methods of Core: %q, want %q", methods, want)
	}
	handle := reflect.TypeOf((*Endpoint)(nil)).Elem()
	var exported []string
	for i := range handle.NumMethod() {
		if m := handle.Method(i); m.IsExported() {
			exported = append(exported, m.Name)
		}
	}
	if want := []string{"Close"}; !slices.Equal(exported, want) {
		t.Errorf("exported methods of Endpoint: %q, want %q", exported, want)
	}
	spec := reflect.TypeOf(Spec{})
	var fields []string
	for i := range spec.NumField() {
		fields = append(fields, spec.Field(i).Name)
	}
	if want := []string{"Config", "Options", "TakeName", "Session"}; !slices.Equal(fields, want) {
		t.Errorf("fields of Spec: %q, want %q", fields, want)
	}
}

// Which commands open through the door is a list too.
func TestWhoImportsTheDoor(t *testing.T) {
	var got []string
	err := filepath.WalkDir("../../cmd", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		for _, im := range file.Imports {
			p, err := strconv.Unquote(im.Path.Value)
			if err != nil {
				return err
			}
			if p == "github.com/bogworks/mash/internal/mashdoor" {
				got = append(got, strings.TrimPrefix(filepath.ToSlash(filepath.Dir(path)), "../../"))
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if got = slices.Compact(got); !slices.Equal(got, []string{"cmd/mash", "cmd/mash-mail"}) {
		t.Errorf("the packages under cmd/ that import the door: %q, want cmd/mash and cmd/mash-mail", got)
	}
}
