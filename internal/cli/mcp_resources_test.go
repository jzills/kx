package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/jzills/kx/internal/docs"
	"github.com/jzills/kx/internal/kinds"
	"github.com/jzills/kx/internal/state"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// readResource reads one resource through the protocol and returns its text.
func readResource(t *testing.T, session *mcp.ClientSession, uri string) string {
	t.Helper()
	result, err := session.ReadResource(context.Background(), &mcp.ReadResourceParams{URI: uri})
	if err != nil {
		t.Fatalf("ReadResource %s: %v", uri, err)
	}
	if len(result.Contents) != 1 || result.Contents[0].URI != uri {
		t.Fatalf("ReadResource %s: contents = %+v, want one entry for that URI", uri, result.Contents)
	}
	return result.Contents[0].Text
}

// seedListing saves a two-row listing as the user's current entry.
func seedListing(t *testing.T, deps mcpDeps) {
	t.Helper()
	if err := deps.State.Save(state.State{
		Resources: state.NewOrderedResources([]state.Resource{
			{Name: "api", Kind: kinds.Deployment, Namespace: "prod"},
			{Name: "web", Kind: kinds.Deployment, Namespace: "prod"},
		}),
		Namespace: "prod",
		Query:     &state.Query{Resource: "deploy", Args: []string{}},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
}

// kx://listing is the user's own listing, so its rows carry the indexes kx
// describe 3 resolves whether or not --write-listings is on. It used to drop
// them with the flag off, extending a rule meant for listings the agent made
// and never saved, so "the third one" had to be counted off the rows.
func TestListingResourceCarriesIndexes(t *testing.T) {
	for _, write := range []bool{false, true} {
		deps := mcpTestDeps(t, &recordingKubectl{})
		deps.WriteListings = write
		seedListing(t, deps)

		var document listingDocument
		text := readResource(t, connectMCP(t, deps), resourceListingURI)
		if err := json.Unmarshal([]byte(text), &document); err != nil {
			t.Fatalf("write=%v: %v\n%s", write, err, text)
		}
		if document.Listing == nil || len(document.Listing.Resources) != 2 {
			t.Fatalf("write=%v: listing = %+v, want the two seeded rows", write, document.Listing)
		}
		if first := document.Listing.Resources[0]; first.Kind != "Deployment" || first.Name != "api" {
			t.Errorf("write=%v: first row = %+v, want Deployment api", write, first)
		}
		for i, row := range document.Listing.Resources {
			if row.Index != i+1 {
				t.Errorf("write=%v: row %d index = %d, want %d", write, i, row.Index, i+1)
			}
		}
		if q := document.Listing.Query; q == nil || q.Command != "get" || q.Resource != "deploy" {
			t.Errorf("write=%v: query = %+v, want kx get deploy", write, q)
		}
	}
}

// A listing made in another context names resources on that cluster, and
// the same names here may be other resources. kx refuses an index into it,
// but a row's kind and name copied out of the document would not be, so the
// document says so in a field of its own. A listing made here is the
// control: it carries no such field.
func TestListingResourceFlagsAnotherContext(t *testing.T) {
	for _, tc := range []struct {
		listed string
		want   string
	}{
		{"staging", "This listing was made in context 'staging'; the current context is 'test'. " +
			"Its rows name resources there, and kx refuses their indexes until the user lists again here."},
		{"test", ""},
	} {
		deps := mcpTestDeps(t, &recordingKubectl{})
		if err := deps.State.Save(state.State{
			Resources: state.NewOrderedResources([]state.Resource{
				{Name: "api", Kind: kinds.Pod, Namespace: "default"},
			}),
			Namespace: "default",
			Context:   tc.listed,
			Query:     &state.Query{Resource: "pods", Args: []string{}},
		}); err != nil {
			t.Fatalf("Save: %v", err)
		}
		var document listingDocument
		text := readResource(t, connectMCP(t, deps), resourceListingURI)
		if err := json.Unmarshal([]byte(text), &document); err != nil {
			t.Fatalf("%s: %v\n%s", tc.listed, err, text)
		}
		if document.Listing == nil || document.Listing.Context != tc.listed {
			t.Fatalf("%s: listing = %+v, want one listed in %s", tc.listed, document.Listing, tc.listed)
		}
		if document.OtherContext != tc.want {
			t.Errorf("listed in %s: otherContext = %q, want %q", tc.listed, document.OtherContext, tc.want)
		}
	}
}

// Before any kx get there is no listing, which is an answer rather than an
// error: a client attaching @kx:kx://listing on a fresh install should see
// that there is nothing listed, not a failed read.
func TestListingResourceWithNoHistoryIsNull(t *testing.T) {
	text := readResource(t, connectMCP(t, mcpTestDeps(t, &recordingKubectl{})), resourceListingURI)
	if !strings.Contains(text, `"listing": null`) || !strings.Contains(text, `"context": "test"`) {
		t.Errorf("kx://listing with no history =\n%s\nwant a null listing beside the current context", text)
	}
}

// Reading a resource writes nothing: the state file is byte for byte what it
// was, with the flag on, where the listing tools would save.
func TestResourcesWriteNothing(t *testing.T) {
	deps := mcpTestDeps(t, &recordingKubectl{})
	deps.WriteListings = true
	seedListing(t, deps)
	before, err := os.ReadFile(deps.State.Path)
	if err != nil {
		t.Fatal(err)
	}
	session := connectMCP(t, deps)
	for _, uri := range []string{resourceContextURI, resourceMarksURI, resourceListingURI} {
		readResource(t, session, uri)
	}
	after, err := os.ReadFile(deps.State.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("state file changed across resource reads:\nbefore %s\nafter  %s", before, after)
	}
}

func TestContextResourceNamesWhereToolsReach(t *testing.T) {
	deps := mcpTestDeps(t, &recordingKubectl{namespace: "staging"})
	deps.WriteListings = true
	var document contextDocument
	text := readResource(t, connectMCP(t, deps), resourceContextURI)
	if err := json.Unmarshal([]byte(text), &document); err != nil {
		t.Fatal(err)
	}
	want := contextDocument{Version: "1.2.3", Context: "test", Namespace: "staging", WriteListings: true}
	if document != want {
		t.Errorf("kx://context = %+v, want %+v", document, want)
	}
}

// kx://marks holds what list_marks returns, so attaching it and calling the
// tool cannot disagree.
func TestMarksResourceMatchesListMarks(t *testing.T) {
	deps := mcpTestDeps(t, &recordingKubectl{})
	if err := deps.State.SaveMark("culprit", state.Mark{Resource: state.Resource{Name: "api", Kind: kinds.Deployment, Namespace: "prod"}}); err != nil {
		t.Fatal(err)
	}
	session := connectMCP(t, deps)
	text := readResource(t, session, resourceMarksURI)
	if !strings.Contains(text, `"name": "culprit"`) {
		t.Fatalf("kx://marks =\n%s\nwant the culprit mark", text)
	}
	call, err := session.CallTool(context.Background(), &mcp.CallToolParams{Name: "list_marks"})
	if err != nil {
		t.Fatal(err)
	}
	var fromResource, fromTool listMarksOutput
	if err := json.Unmarshal([]byte(text), &fromResource); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(call.StructuredContent)
	if err := json.Unmarshal(raw, &fromTool); err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(fromResource)
	b, _ := json.Marshal(fromTool)
	if !bytes.Equal(a, b) {
		t.Errorf("kx://marks = %s, list_marks = %s", a, b)
	}
}

// Every page kx docs can name is a resource, so the @ menu offers the same
// set the docs command does, and each reads back as that page's Markdown.
func TestEveryDocsTopicIsAResource(t *testing.T) {
	topics, err := docs.Topics()
	if err != nil {
		t.Fatal(err)
	}
	session := connectMCP(t, mcpTestDeps(t, &recordingKubectl{}))
	listed := map[string]bool{}
	for resource, err := range session.Resources(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		listed[resource.URI] = true
	}
	for _, page := range topics {
		if uri := resourceDocsPrefix + page.Slug(); !listed[uri] {
			t.Errorf("%s is a docs topic with no resource", uri)
		}
	}
	if len(listed) != len(topics)+3 {
		t.Errorf("resources = %d, want %d docs pages and context, marks and listing", len(listed), len(topics))
	}

	page := topics[0]
	text := readResource(t, session, resourceDocsPrefix+page.Slug())
	if !strings.HasPrefix(text, "# "+page.Title+"\n") || !strings.Contains(text, page.URL) {
		t.Errorf("%s = %.200q, want the page under its title and its URL", page.Slug(), text)
	}
}

// A listing taken with a credential on the command line saves it in the
// query it is rerun from, and kx://listing goes into an agent's context, so a
// bearer token typed into kx get reached the model provider. Both spellings
// are redacted, and a proxy URL carrying a password; the other flags, and
// the saved entry itself, are left as typed, which is the control that the
// args are there to be read at all.
func TestListingResourceRedactsCredentials(t *testing.T) {
	typed := []string{
		"--token=eyJsecret", "--password", "hunter2", "--proxy-url=http://alice:s3cret@proxy:3128",
		"-l", "app=api", "--username=admin",
	}
	deps := mcpTestDeps(t, &recordingKubectl{})
	if err := deps.State.Save(state.State{
		Resources: state.NewOrderedResources([]state.Resource{
			{Name: "api", Kind: kinds.Pod, Namespace: "default"},
		}),
		Namespace: "default",
		Context:   "test",
		Query:     &state.Query{Resource: "pods", Args: typed},
	}); err != nil {
		t.Fatalf("Save: %v", err)
	}
	text := readResource(t, connectMCP(t, deps), resourceListingURI)
	var document listingDocument
	if err := json.Unmarshal([]byte(text), &document); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if document.Listing == nil || document.Listing.Query == nil {
		t.Fatalf("listing = %+v, want the seeded query", document.Listing)
	}
	want := []string{
		"--token=<redacted>", "--password", "<redacted>", "--proxy-url=<redacted>",
		"-l", "app=api", "--username=admin",
	}
	if got := document.Listing.Query.Args; !slices.Equal(got, want) {
		t.Errorf("args = %q, want %q", got, want)
	}
	for _, secret := range []string{`eyJsecret`, `"hunter2"`, `s3cret`} {
		if strings.Contains(text, secret) {
			t.Errorf("resource carries %s:\n%s", secret, text)
		}
	}
	entry, err := deps.State.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !slices.Equal(entry.Query.Args, typed) {
		t.Errorf("saved args = %q, want them as typed, %q", entry.Query.Args, typed)
	}
}

// The redaction is of a copy: the args it is handed are the entry's own,
// and the listing resource reads them back from disk on every call, so a
// redaction in place would show no test the difference until a caller
// reused the entry. A proxy URL with no user is the control for the one
// that has one.
func TestWithoutCredentialsLeavesItsArgsAlone(t *testing.T) {
	args := []string{"--token", "eyJsecret", "--proxy-url=http://proxy:3128", "--proxy-url", "alice:pw@proxy:3128"}
	typed := slices.Clone(args)
	got := withoutCredentials(args)
	want := []string{"--token", "<redacted>", "--proxy-url=http://proxy:3128", "--proxy-url", "<redacted>"}
	if !slices.Equal(got, want) {
		t.Errorf("withoutCredentials = %q, want %q", got, want)
	}
	if !slices.Equal(args, typed) {
		t.Errorf("args after the call = %q, want them as typed, %q", args, typed)
	}
	if empty := withoutCredentials([]string{}); empty == nil {
		t.Error("withoutCredentials of no args = nil, which encodes as null rather than []")
	}
}
