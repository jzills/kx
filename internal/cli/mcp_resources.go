package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jzills/kx/internal/docs"
	"github.com/jzills/kx/internal/state"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The resources: what the user can attach with @ in a client, and what an
// agent can read without a tool call. Each is a fixed URI rather than a
// template, because a client's @ menu lists fixed resources and may not list
// templates.
//
// Like the tools, none reaches the cluster: each reads kx's own state,
// kubeconfig or embedded documentation. And like every kx read, a read of a
// state file in a format this kx does not write resets that file (see
// state.ErrSchemaChanged), the only write a resource can make. The ones that
// read state or kubeconfig run under locked, as every tool but docs and scan
// does, so a read never interleaves with a mark write or a discovery refresh.

const (
	resourceContextURI = "kx://context"
	resourceMarksURI   = "kx://marks"
	resourceListingURI = "kx://listing"
	resourceDocsPrefix = "kx://docs/"
	resourceJSON       = "application/json"
	resourceMarkdown   = "text/markdown"
)

func registerMCPResources(server *mcp.Server, deps mcpDeps) {
	server.AddResource(&mcp.Resource{
		URI:      resourceContextURI,
		Name:     "context",
		Title:    "Current kubeconfig context",
		MIMEType: resourceJSON,
		Description: "The kubeconfig context and namespace kx reads right now, and the kx version " +
			"serving them. The server follows kubeconfig live, so this is the cluster the next " +
			"tool call reaches.",
	}, deps.serializedResource(deps.contextResource))

	server.AddResource(&mcp.Resource{
		URI:      resourceMarksURI,
		Name:     "marks",
		Title:    "kx marks",
		MIMEType: resourceJSON,
		Description: "The marks: names the user pinned to resources with kx mark, or an agent with " +
			"the mark tool. Each is usable as a tool target's mark.",
	}, deps.serializedResource(deps.marksResource))

	server.AddResource(&mcp.Resource{
		URI:         resourceListingURI,
		Name:        "listing",
		Title:       "The user's current kx listing",
		MIMEType:    resourceJSON,
		Description: listingResourceDescription,
	}, deps.serializedResource(deps.listingResource))

	// Not serialized, as the docs tool is not: the pages are embedded at build
	// time, and nothing a concurrent call does can change them.
	pages, err := docs.Topics()
	if err != nil {
		// The corpus is embedded, so this fails at build time in practice;
		// the docs tool reports the same error on its first call.
		return
	}
	for _, page := range pages {
		server.AddResource(&mcp.Resource{
			URI:         resourceDocsPrefix + page.Slug(),
			Name:        "docs/" + page.Slug(),
			Title:       page.Title,
			MIMEType:    resourceMarkdown,
			Description: page.Description,
		}, docsResource(page))
	}
}

// listingResourceDescription says what a row carries. Its index is there
// with --write-listings off too: the rule that keeps indexes out of tool
// output guards numbers from a listing the agent made and never saved,
// which mean nothing in the user's terminal. This is the user's own listing,
// so each index is the one kx describe 3 resolves.
const listingResourceDescription = "The listing the user's kx commands resolve against now — " +
	"what the last kx get, kx diag, kx tree or kx top saved, or the one kx state moved to: the " +
	"command that made it, its context and namespace, and its rows in order, each with its index, " +
	"kind, name and namespace. The index is the number the user types in kx, read live: if the " +
	"user lists again, it can name a different row. To act on a row, pass its index as the " +
	"target, not its kind and name: kx refuses an index from a listing made in another context, " +
	"and a name copied from it would reach a resource of the same name on this cluster. " +
	"otherContext is set when that is the case."

// serializedResource is serialized for a resource handler.
func (d mcpDeps) serializedResource(handler mcp.ResourceHandler) mcp.ResourceHandler {
	return func(ctx context.Context, req *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		var result *mcp.ReadResourceResult
		err := d.locked(func() error {
			var err error
			result, err = handler(ctx, req)
			return err
		})
		return result, err
	}
}

// jsonResource is one JSON document as a resource's whole contents.
func jsonResource(uri string, document any) (*mcp.ReadResourceResult, error) {
	text, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return nil, err
	}
	return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
		URI: uri, MIMEType: resourceJSON, Text: string(text),
	}}}, nil
}

type contextDocument struct {
	Version   string `json:"version"`
	Context   string `json:"context"`
	Namespace string `json:"namespace"`
	// WriteListings tells the agent whether what it lists becomes the user's
	// listing, and so whether rows carry indexes.
	WriteListings bool `json:"writeListings"`
}

func (d mcpDeps) contextResource(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	return jsonResource(resourceContextURI, contextDocument{
		Version:       d.Version,
		Context:       d.Kubectl.CurrentContext(),
		Namespace:     d.Kubectl.CurrentNamespace(),
		WriteListings: d.WriteListings,
	})
}

func (d mcpDeps) marksResource(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	document, err := d.marksDocument()
	if err != nil {
		return nil, err
	}
	return jsonResource(resourceMarksURI, document)
}

// listingDocument is kx://listing. Context is the one kx reads now, beside
// the listing's own, so an agent can see that a listing taken on another
// cluster no longer matches where its tools reach.
type listingDocument struct {
	Context string            `json:"context"`
	Listing *listingEntryJSON `json:"listing"`
	// OtherContext says the listing was made in another context, in the
	// words kx uses to refuse an index into it. Its rows name resources on
	// that cluster, and the same names here may be other resources, so an
	// agent comparing two context strings is not left to notice.
	OtherContext string `json:"otherContext,omitempty"`
}

// listingEntryJSON is kx state --json's entry without its position in the
// stack: kx state 2 is a step through the user's history, not a resource to
// name, and nothing here takes it.
type listingEntryJSON struct {
	Context       string          `json:"context,omitempty"`
	Namespace     string          `json:"namespace,omitempty"`
	AllNamespaces bool            `json:"allNamespaces,omitempty"`
	Query         *stateQueryJSON `json:"query"`
	ByAgent       bool            `json:"byAgent,omitempty"`
	Resources     []stateRowJSON  `json:"resources"`
}

func (d mcpDeps) listingResource(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
	document := listingDocument{Context: d.Kubectl.CurrentContext()}
	entry, err := d.State.Load()
	if errors.Is(err, state.ErrNoState) {
		// No listing yet is an answer, not a failure: the user has not run
		// kx get, or cleared the stack.
		return jsonResource(resourceListingURI, document)
	}
	if err != nil {
		return nil, err
	}
	// The same conversion kx state --json makes, so the two cannot disagree
	// about a row's namespace or the query's spelling. They differ only in
	// the credentials redacted from the query's args, since this goes to an
	// agent and kx state --json to the user's terminal.
	full := stateJSONOf(entry, 0, 0)
	if full.Query != nil {
		full.Query.Args = withoutCredentials(full.Query.Args)
	}
	listing := &listingEntryJSON{
		Context: full.Context, Namespace: full.Namespace, AllNamespaces: full.AllNamespaces,
		Query: full.Query, ByAgent: full.ByAgent, Resources: full.Resources,
	}
	document.Listing = listing
	if entry.Context != "" && document.Context != "" && entry.Context != document.Context {
		document.OtherContext = fmt.Sprintf(
			"This listing was made in context '%s'; the current context is '%s'. Its rows name "+
				"resources there, and kx refuses their indexes until the user lists again here.",
			entry.Context, document.Context)
	}
	return jsonResource(resourceListingURI, document)
}

// credentialFlags are kubectl's flags whose value is or can carry a secret,
// each with what the listing shows in its place. kx forwards them and saves
// them in the query an entry is rerun from, so a listing taken with --token
// carries the token.
var credentialFlags = map[string]func(string) string{
	"--token":     func(string) string { return redactedValue },
	"--password":  func(string) string { return redactedValue },
	"--proxy-url": withoutUserinfo,
}

// redactedValue stands in for a credential here and for a Secret's values
// in get_yaml, so an agent meets one marker for anything kx hid.
const redactedValue = "<redacted>"

// withoutUserinfo is a URL redacted whole when it carries a user, since
// that is where its password goes, and unchanged otherwise. Any @ counts,
// rather than what url.Parse makes of it, which for a URL typed without
// its scheme is no user at all.
func withoutUserinfo(value string) string {
	if strings.Contains(value, "@") {
		return redactedValue
	}
	return value
}

// withoutCredentials is a copy of args with every credential flag's value
// redacted, in either spelling, --token=value or --token value. The listing
// goes into an agent's context, and from there to its model provider, while
// the saved query stays as typed so a refresh still reruns it.
func withoutCredentials(args []string) []string {
	redacted := make([]string, len(args))
	copy(redacted, args)
	for i := 0; i < len(redacted); i++ {
		name, value, joined := strings.Cut(redacted[i], "=")
		redact, ok := credentialFlags[name]
		switch {
		case !ok:
		case joined:
			redacted[i] = name + "=" + redact(value)
		case i+1 < len(redacted):
			i++
			redacted[i] = redact(redacted[i])
		}
	}
	return redacted
}

// docsResource is one documentation page, as the Markdown it was written in
// with its title on top and the published URL after it.
func docsResource(page docs.Page) mcp.ResourceHandler {
	uri := resourceDocsPrefix + page.Slug()
	text := "# " + page.Title + "\n\n" + page.Body + "\n\n" + page.URL + "\n"
	return func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{
			URI: uri, MIMEType: resourceMarkdown, Text: text,
		}}}, nil
	}
}
