package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/jzills/kx/internal/config"
	"github.com/jzills/kx/internal/events"
	"github.com/jzills/kx/internal/index"
	"github.com/jzills/kx/internal/kinds"
	"github.com/jzills/kx/internal/kubectl"
	"github.com/jzills/kx/internal/render"
	"github.com/jzills/kx/internal/state"
	"github.com/jzills/kx/internal/web"
	"github.com/spf13/cobra"
)

// EventsCommand shows Kubernetes events for an indexed resource.
type EventsCommand struct {
	Kubectl kubectl.Service
	State   IndexResolver
	Events  events.Service
	// Since is the instant this run's window opens, or the zero time when
	// there is no window. Set once for the whole run rather than per index,
	// so several indexes in one listing are measured against one moment.
	Since time.Time
}

func (c EventsCommand) Execute(ctx context.Context, ref state.Ref) ([]events.Row, error) {
	name, namespace, kind, err := c.State.Resolve(ref)
	if err != nil {
		return nil, err
	}
	return c.executeResolved(ctx, kind, name, namespace, ref)
}

// ExecuteResource fetches events for a resource that is already resolved —
// from an index, or named outright by an MCP client, which has no index (and
// no Ref) to give. The staleness check below then carries the zero Ref, whose
// Error() reads sensibly with no index or mark to name.
func (c EventsCommand) ExecuteResource(ctx context.Context, kind kinds.Kind, name, namespace string) ([]events.Row, error) {
	return c.executeResolved(ctx, kind, name, namespace, state.Ref{})
}

func (c EventsCommand) executeResolved(ctx context.Context, kind kinds.Kind, name, namespace string, ref state.Ref) ([]events.Row, error) {
	all, err := c.Events.Get(ctx, namespace)
	if err != nil {
		return nil, err
	}
	matched := c.Events.Filter(all, name, kind)
	if len(matched) == 0 {
		// Deleted resources keep their events for about an hour, so only an
		// empty result is worth a staleness check — a resource with events is
		// evidently still known to the cluster.
		//
		// Checked before the window narrows anything, deliberately: an object
		// whose events are all older than --since has plainly not been deleted,
		// and probing for it would spend a kubectl subprocess to learn what its
		// events already said.
		if err := ensureExists(c.Kubectl, kind, name, namespace, ref); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return events.Rows(events.Within(matched, c.Since)), nil
}

// eventsSortUsage describes kx events' --sort, and eventsSortLong is the
// paragraph its help carries.
const (
	eventsSortUsage = "Sort the events by their columns: '-type,age' puts Warnings first, the newest first in each"
	eventsSortLong  = "--sort orders each table by its columns, named separated by commas as " +
		"the header reads them, with a leading '-' to sort one from largest down: TYPE, REASON, " +
		"KIND and MESSAGE as text, AGE as a duration, so 'age' puts the newest first. Ties keep " +
		"the order the cluster returned them in."
)

// sortEvents orders one resource's events by a --sort over the columns kx
// events prints, stably, so whatever the keys tie on keeps the cluster's
// order. AGE's cell is the event's age in whole seconds at now rather than
// the "3m ago" the table shows: that text rounds two events a few seconds
// apart to one age, and the cells are only sorted, never shown.
func sortEvents(rows []events.Row, keys []index.SortKey, now time.Time) ([]events.Row, error) {
	if len(keys) == 0 {
		return rows, nil
	}
	cells := make([][]string, len(rows))
	for i, row := range rows {
		age := ""
		if !row.Timestamp.IsZero() {
			age = strconv.FormatInt(int64(now.Sub(row.Timestamp)/time.Second), 10)
		}
		cells[i] = []string{row.Type, row.Reason, row.Kind, age, row.Message, strconv.Itoa(i)}
	}
	sorted, err := index.SortRows(render.EventsHeaders, cells, keys)
	if err != nil {
		return nil, sortError(err)
	}
	ordered := make([]events.Row, len(rows))
	for i, line := range sorted {
		at, _ := strconv.Atoi(line[len(line)-1])
		ordered[i] = rows[at]
	}
	return ordered, nil
}

func newEventsCommand(services Services) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "events <index>...",
		Short: "Show Kubernetes events for one or more indexed resources.",
		Long: "Shows Kubernetes events recorded against the exact object each index names — " +
			"unlike kx logs, this doesn't reach into the Pods a Deployment or StatefulSet owns.\n\n" +
			"--since bounds how far back the listing looks, in the same vocabulary kx diag reads — " +
			config.DurationUnits + ": " + config.DurationExamples + ". " +
			"Without it every event the cluster still holds is listed — on a default cluster roughly the last " +
			"hour, since that is how long the API server keeps an event before dropping it. Set events_max_age " +
			"in config.toml to choose a window once rather than per run.\n\n" + eventsSortLong,
		Example: "  kx events 1\n  kx events 1 2\n  kx events 1 --since 30m\n  kx events deploy/api -n prod\n" +
			"  kx events 1 --sort -type,age\n  kx events 1..3\n  kx events 3..",
		Args: minArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			// The cluster --context names, beside kind/name; beside an index
			// it is refused before anything is read.
			services := services.forCluster(contextScope(cmd))
			resolved, err := resolveTargets(services, "indexes", args,
				append(namespaceScope(cmd), contextScope(cmd)...))
			if err != nil {
				return err
			}
			// Parsed before the API server is read, so a typo fails on the
			// flag rather than after a listing has been fetched.
			since, _ := cmd.Flags().GetString("since")
			window, err := resolveWindow(since, services.Config.EventsMaxAge)
			if err != nil {
				return err
			}
			// Checked against the columns before the API server is read, as
			// --since is, and by presence: '--sort ""' names no column.
			spec, _ := cmd.Flags().GetString("sort")
			if cmd.Flags().Changed("sort") && spec == "" {
				return sortSpecError("")
			}
			keys, err := sortKeysOf(spec)
			if err != nil {
				return err
			}
			if _, err := index.SortRows(render.EventsHeaders, nil, keys); err != nil {
				return sortError(err)
			}
			client, err := services.Kubernetes()
			if err != nil {
				return err
			}
			command := EventsCommand{
				Kubectl: services.Kubectl,
				State:   services.State,
				Events:  events.APIService{Client: client},
				Since:   events.Cutoff(window),
			}
			for position, target := range resolved {
				stop := render.Status("fetching events")
				rows, err := command.Execute(cmd.Context(), target.Ref)
				stop()
				if err != nil {
					return err
				}
				if rows, err = sortEvents(rows, keys, time.Now()); err != nil {
					return err
				}
				extra := ""
				if len(rows) > 0 {
					extra = itemCount(len(rows))
				}
				if position > 0 {
					render.Blank()
				}
				render.Banner(string(target.Kind), target.Name, target.Namespace, extra,
					render.WindowLabel(window))
				render.EventsTable(rows, window)
			}
			return nil
		},
	}
	cmd.Flags().String("since", "", sinceUsage(
		"Only events newer than this; "+config.DurationUnits+": "+config.DurationExamples+".",
		"events_max_age", services.Config.EventsMaxAge,
		"every event the cluster still holds is listed"))
	cmd.Flags().String("sort", "", eventsSortUsage)
	cmd.Flags().StringP("namespace", "n", "", typedNamespaceUsage)
	cmd.Flags().String("context", "", typedContextUsage)
	return cmd
}

// topRoundingLong says why kx top's percentages can sit a little away from
// kx diag's. It is documented rather than fixed because the fix is to
// read the metrics API, and kx top is kubectl top's table on purpose: the
// usage columns are the ones kubectl prints, figure for figure.
const topRoundingLong = "A Pod's CPU% and MEM% are worked out from the usage kubectl top prints, " +
	"which is already rounded: CPU up to a whole millicore and memory down to a whole " +
	"mebibyte. So MEM% can read under the true figure by up to one mebibyte's share of " +
	"the limit — two points on a 64Mi limit, less on a larger one — and a container that " +
	"is nearly idle can show 1% CPU. The report from `kx diag` reads exact " +
	"usage from the metrics API, so its 'Memory at N% of limit' is the one to trust " +
	"when the two differ."

func newTopCommand(services Services) *cobra.Command {
	var kubectlFlags *kubectlArgs
	cmd := &cobra.Command{
		Use:        "top [resource] [kubectl flags]",
		SuggestFor: []string{"usage", "metrics", "stats"},
		Short:      "List CPU/memory usage for Pods (default) or Nodes and assign index numbers, like kx get; shows usage as a percent of limits (Pods) or capacity (Nodes) unless --no-limits.",
		Long:       "Lists Pod or Node CPU and memory usage with kubectl top, assigns indexes, and shows CPU%/MEM% — computed against each Pod's limits for Pods, native to kubectl for Nodes.\n\n" + topRoundingLong + "\n\n" + topSortLong + "\n\n" + limitLong,
		Example: "  kx top\n  kx top nodes\n  kx top -m web\n  kx top --no-limits\n" +
			"  kx top --html\n  kx top --json\n  kx top --out top.html\n  kx top --sort -mem%,-cpu%\n  kx top --sort -mem% --limit 10\n  kx top nodes --sort -cpu%\n  kx top --sort-by=memory",
		// `resource` means something narrower here than it does to kx get.
		Annotations: map[string]string{"arg.resource": "'pods' (the default) or 'nodes'"},
	}
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		positional, forward := kubectlArgv(cmd, args, kubectlFlags)
		flags := cmd.Flags()
		match, _ := flags.GetString("match")
		// Refused before kubectl is asked, as kx get refuses it.
		if match != "" {
			if err := matchFormatError(forward); err != nil {
				return err
			}
		}
		noLimits, _ := flags.GetBool("no-limits")
		asJSON, _ := flags.GetBool("json")
		html, _ := flags.GetBool("html")
		noOpen, _ := flags.GetBool("no-open")
		out, _ := flags.GetString("out")
		hasPort := flags.Changed("port")
		port, _ := flags.GetInt("port")
		wantsHTML := impliedHTML(html, out)
		htmlOpts := htmlOptions{Enabled: wantsHTML, Port: port, NoOpen: noOpen, Out: out}
		if err := htmlOpts.validate(hasPort, noOpen); err != nil {
			return err
		}
		if asJSON && wantsHTML {
			return fmt.Errorf(
				"'--json' cannot be combined with '%s' — one is for a "+
					"machine and the other for a browser.", htmlFlagName(html))
		}
		// Both are built from the numbered rows, and another cluster's
		// listing has none: the document would report an empty namespace.
		crossCluster := clusterFlagIn(forward)
		if crossCluster != "" && (asJSON || wantsHTML) {
			flag := "--json"
			if wantsHTML {
				flag = htmlFlagName(html)
			}
			return fmt.Errorf(
				"'%s' cannot be combined with '%s' — kx can't index another "+
					"cluster's listing, and the report is built from the indexed one.",
				flag, crossCluster)
		}

		// A leading non-flag token names the resource type, mirroring
		// how `kx get`/`kx <kind>` resolve kind shorthands. A
		// recognized Pod or Node shorthand is consumed either way —
		// `kx top pods` must strip "pods" the same way `kx top nodes`
		// strips "nodes", or it leaks through to kubectl as a pod-name
		// filter instead of a resource type. Anything else (including
		// no token at all) falls through to the pods path completely
		// unchanged, exactly as it worked before this argument existed.
		nodes := false
		topArg := ""
		if len(positional) > 0 {
			switch kinds.Normalize(positional[0]) {
			case kinds.Node:
				nodes = true
				topArg = "nodes"
				positional = positional[1:]
			case kinds.Pod:
				positional = positional[1:]
			}
		}
		// What follows the resource is kubectl's, then its flags.
		rest := append(positional[:len(positional):len(positional)], forward...)
		// --sort is kx's, kept apart from kubectl's args (state.Query.Sort).
		sortSpec, _ := flags.GetString("sort")
		if flags.Changed("sort") {
			if sortSpec == "" {
				return sortSpecError("")
			}
			if err := sortRefusal(sortSpec, rest); err != nil {
				return err
			}
		}
		limitValue, _ := flags.GetInt("limit")
		limit, err := limitOf(flags.Changed("limit"), limitValue)
		if err != nil {
			return err
		}
		if err := limitRefusal(limit, rest); err != nil {
			return err
		}

		// kubectl rejects -A on `top node` with its own error, naming its
		// own command; -n it accepts and ignores. Both are refused here
		// instead, in kx's voice and before kubectl is spawned, because a
		// Node has no namespace either flag could be talking about. kx top
		// pods is untouched — see clusterScopedScopeError.
		if nodes {
			if flag := scopeFlagIn(rest); flag != "" {
				return clusterScopedScopeError(flag, "nodes")
			}
			// --no-limits skips the second kubectl call that fetches each
			// pod's limits, so the percentage columns can be computed.
			// kubectl reports a node's own CPU%/MEM% against its capacity,
			// in the same table — there is no extra call to skip and no
			// column that goes away, so the flag did nothing at all here.
			if noLimits {
				return errors.New(
					"'--no-limits' cannot be combined with 'nodes' — kubectl " +
						"reports a Node's CPU% and MEM% against its capacity, " +
						"in the same call, so there are no limits to skip.")
			}
		}
		// kx top registers the flags of both kubectl top pod and kubectl
		// top node, since which one runs is only known now. A flag of the
		// other is refused here, naming the resource it does not fit.
		subcommand, resource := "top pod", "pods"
		if nodes {
			subcommand, resource = "top node", "nodes"
		}
		if flag := kubectlFlags.outside(subcommand); flag != "" {
			return fmt.Errorf(
				"'%s' cannot be combined with '%s' — it is a flag of %s only.",
				flag, resource, joinAnd(kubectlFlags.definers(flag)))
		}
		// After that check, so --sum beside nodes is still refused as the
		// Pod flag it is rather than for the sort.
		if err := sumSortRefusal(sortSpec, rest); err != nil {
			return err
		}

		output, resourceLabel, namespace, scopedAllNamespaces, err :=
			topListing(services, nodes, match, rest, noLimits, "", sortSpec, limit)
		if err != nil {
			return err
		}
		if asJSON {
			// namespace is the caption's by this point: an -A listing has
			// had it overwritten with the words "all namespaces" just
			// above, and putting that in a document is what kx scan's
			// "scope" used to do — indistinguishable from a namespace
			// genuinely called that. The boolean carries the scope instead.
			//
			// A node listing needs no guard of its own: ExecuteNodes
			// returns an empty namespace because a Node is cluster-scoped,
			// so there is nothing here to blank.
			subject := scanSubject{
				Namespace: namespace, AllNamespaces: scopedAllNamespaces, Match: match,
			}
			if scopedAllNamespaces {
				subject.Namespace = ""
			}
			document, err := topJSON(subject, resourceLabel, topPageRows(output))
			if err != nil {
				return err
			}
			render.Raw(document)
			return nil
		}
		// Nothing of kx's on stdout when a program is reading it, as for
		// kx get (showListing): neither the caption another cluster's rows
		// would be headed by, nor an emptied listing, which goes to stderr
		// where kubectl reports one.
		machine := programReadsStdout(rest)
		if crossCluster != "" && !machine {
			render.Caption(crossClusterCaption(crossCluster))
		}
		if machine && output.Empty() {
			render.EmptyListingNotice(resourceLabel, namespace, match)
			// Saved like any other listing (TopCommand.Execute), so the
			// indexes it retired are owed the way back — on stderr, beside
			// the notice, since stdout is being read.
			if !output.Unnumbered {
				render.PreviousListingNoteErr(previousListing(services))
			}
		} else {
			render.IndexedTable(output, resourceLabel, namespace)
			// As for kx get (showListing): only a listing kx saved replaced
			// one, so only under that is there a way back to offer.
			if output.Empty() && !output.Unnumbered {
				render.PreviousListingNote(previousListing(services))
			}
		}
		if !htmlOpts.Enabled {
			return nil
		}

		label := kinds.PluralDisplay(resourceLabel)
		meta, err := pageMeta(services.Config.Theme, "top · "+label,
			invocation("top", topArg, scopeArgs(namespace, scopedAllNamespaces), matchFlag(match),
				sortFlag(sortSpec), limitFlag(limit), portFlag(port)))
		if err != nil {
			return err
		}
		page, err := web.RenderTop(web.TopPage{
			Meta: meta, Scope: scopeCaption(label, namespace), Match: match,
			Rows: topPageRows(output),
		})
		if err != nil {
			return err
		}
		return deliverPage(cmd.Context(), page, htmlOpts)
	}
	cmd.Flags().StringP("match", "m", "", matchUsage)
	cmd.Flags().String("sort", "", topSortUsage)
	cmd.Flags().Int("limit", 0, limitUsage)
	cmd.Flags().Bool("no-limits", false,
		"Skip the CPU%/MEM% columns (one fewer kubectl call)")
	cmd.Flags().Bool("json", false, "Print the listing as JSON instead of a table")
	cmd.Flags().Bool("html", false, "Render the listing as HTML and serve it in a browser")
	cmd.Flags().Int("port", 0, "Port to serve the HTML report on; 0 picks a free one")
	cmd.Flags().Bool("no-open", false, "Serve the HTML report without opening a browser")
	cmd.Flags().String("out", "", "Write the HTML report to this file instead of serving it in a browser")
	// A path, on a command that parses kubectl's flags: unmarked, completion
	// would take it for a plain value and offer no files (takesPlainValue).
	_ = cmd.MarkFlagFilename("out")
	// kubectl's flags that kx also reads, registered first so they keep kx's
	// own usage; registerKubectlFlags gives them kubectl's shape.
	cmd.Flags().StringP("namespace", "n", "",
		"Namespace to list Pods from; defaults to the current namespace. Not for Nodes, which are not in a namespace")
	cmd.Flags().Bool("no-headers", false, "Leave out the header row; kx can't number a table without one")
	cmd.Flags().BoolP("all-namespaces", "A", false,
		"List Pods across every namespace; each row is indexed and carries its own namespace. Not for Nodes, which are not in a namespace")
	kubectlFlags = registerKubectlFlags(cmd, "top pod", "top node")
	// Both subcommands define these and the first to register a flag keeps
	// its usage, so help described top pod's alone, as if nodes could not
	// be sorted; these cover both.
	cmd.Flags().Lookup("sort-by").Usage = "Sort Pods or Nodes by 'cpu' or 'memory'."
	cmd.Flags().Lookup("show-swap").Usage = "Show swap memory for the Pods or Nodes listed."
	return cmd
}
