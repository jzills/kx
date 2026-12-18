package cli

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/jzills/kx/internal/index"
	"github.com/jzills/kx/internal/kinds"
	"github.com/jzills/kx/internal/kubectl"
	"github.com/jzills/kx/internal/render"
	"github.com/jzills/kx/internal/state"
	"github.com/jzills/kx/internal/web"
)

// TopCommand lists pod resource usage, indexed like `kx get`, with usage
// percentages against each pod's limits.
type TopCommand struct {
	Kubectl kubectl.Service
	State   StateWriter
	Index   Indexer
	// Scope is GetCommand.Scope for kx top's pods: the namespace a listing
	// whose arguments name none is taken in, without naming it in the query
	// saved — a refresh's (listingScope), or the one the context gives an
	// agent's top call.
	Scope string
	// Sort is the listing's --sort, empty for none; see GetCommand.Sort.
	Sort string
	// Limit is the listing's --limit, zero for none; see GetCommand.Limit.
	Limit int
}

// EnsureAvailable checks that the cluster's metrics API is registered
// before kx top tries to use it — kubectl top depends on the metrics-server
// add-on, not just kubectl itself, and without this check a missing
// metrics-server surfaces as kubectl's own raw, unhelpful error text.
// Mirrors ScanCommand.EnsureAvailable's preflight-probe shape exactly
// (internal/cli/scan.go): a cheap probe, a friendly message on failure.
func (c TopCommand) EnsureAvailable() error {
	if c.Kubectl.Probe([]string{"get", "--raw", "/apis/metrics.k8s.io/v1beta1"}) != 0 {
		return errors.New("kx top needs metrics-server, which isn't available in " +
			"this cluster — see " +
			"https://github.com/kubernetes-sigs/metrics-server#installation to install it.")
	}
	return nil
}

// Execute returns the indexed table to display, and the namespace it was
// listed from — resolving that costs a `kubectl config view` when no -n was
// given, and the caller needs the same answer for the caption.
func (c TopCommand) Execute(
	filterTerm string, extraArgs []string, noLimits bool,
) (table index.Table, namespace string, err error) {
	keys, err := sortKeysOf(c.Sort)
	if err != nil {
		return index.Table{}, "", err
	}
	// Another cluster's usage is printed as kubectl gives it and never saved,
	// as kx get prints another cluster's listing. The metrics probe and the
	// pod limits the percentages come from both read the current cluster, so
	// neither runs: kubectl's own error says if b has no metrics-server.
	crossCluster := clusterFlagIn(extraArgs) != ""
	if !crossCluster {
		if err := c.EnsureAvailable(); err != nil {
			return index.Table{}, "", err
		}
	}
	scope := replayScope(c.Scope, extraArgs)
	kubectlArgs, headerless := withheldNoHeaders(extraArgs, filterTerm)
	args := append([]string{"top", "pods"}, kubectlArgs...)
	output, err := c.Kubectl.Run(append(args, scope...))
	if err != nil {
		return index.Table{}, "", err
	}
	if crossCluster {
		table, err := unnumberedListing(output, filterTerm, extraArgs, headerless, keys, c.Limit)
		return table, extractNamespace(extraArgs), err
	}
	allNamespaces := allNamespaces(extraArgs)
	// --containers is a different table shape entirely, so it never gets
	// percentage columns — unlike -A, which does (see withUsagePercentages).
	hasContainers := false
	for _, arg := range extraArgs {
		if arg == "--containers" {
			hasContainers = true
			break
		}
	}

	namespace = extractNamespace(extraArgs)
	if namespace == "" && scope != nil {
		namespace = c.Scope
	}
	if namespace == "" {
		namespace = c.Kubectl.CurrentNamespace()
	}
	// Parsed once here: the rows are narrowed by --match and widened with the
	// percentage columns before anything numbers them, and none of that goes
	// back through text on the way.
	headers, rows, _ := index.ParseTable(output)
	// Headerless output that still says something is a shape kx cannot number,
	// and prints as-is. Headerless *and* empty is a listing that found nothing
	// — which is what kubectl top prints for an empty namespace, since "No
	// resources found" goes to stderr — and that is saved below like any other
	// listing, so the indexes it replaces stop resolving.
	if headerless {
		listing, _ := index.ParseListing(output)
		return headerlessRows(listing, filterTerm), namespace, nil
	}
	if headers == nil && strings.TrimSpace(output) != "" {
		// A term cannot narrow what kx cannot read (narrowText), and is
		// refused rather than printed past: kx top --no-headers -m web
		// listed every pod. --no-headers is the exception and never reaches
		// here with a term — it is withheld from the kubectl call so the
		// header comes back to narrow by, and dropped on the way out.
		if _, err := narrowText(output, filterTerm, extraArgs); err != nil {
			return index.Table{}, "", err
		}
		if err := unlimitableError(output, c.Limit); err != nil {
			return index.Table{}, "", err
		}
		raw := c.Index.Add(output)
		raw.Unnumbered = true
		return raw, namespace, nil
	}
	if filterTerm != "" {
		rows = index.FilterRows(headers, rows, filterTerm)
	}
	if !hasContainers && !noLimits {
		headers, rows, err = c.withUsagePercentages(headers, rows, namespace, allNamespaces)
		if err != nil {
			return index.Table{}, "", err
		}
	}
	// After the percentages, so CPU% and MEM% — the columns kubectl top
	// cannot sort by — can be sorted by here.
	if rows, err = index.SortRows(headers, rows, keys); err != nil {
		return index.Table{}, "", sortError(err)
	}
	rows, of := limitedRows(rows, c.Limit)

	indexed := c.Index.AddRows(headers, rows)
	indexed.Of = of
	indexed.Match = filterTerm
	// Saved even when nothing was listed: an empty listing that saved no entry
	// left the previous one resolving indexes. See GetCommand.Execute.
	if extraArgs == nil {
		extraArgs = []string{}
	}
	// An -A listing has no single namespace for the entry — each resource
	// carries its own, read from the table's NAMESPACE column, exactly as
	// `kx get -A` records them.
	entryNamespace := namespace
	if allNamespaces {
		entryNamespace = ""
	}
	// --no-limits is kx's flag, not kubectl's, and recorded beside them: it
	// decides the columns the listing was read from.
	recorded := extraArgs
	if noLimits {
		recorded = append(append([]string{}, extraArgs...), "--no-limits")
	}
	if err := c.State.Save(state.State{
		Resources:     resourcesFrom(indexed.Entries, kinds.Pod),
		Columns:       listingColumns(indexed),
		Namespace:     entryNamespace,
		AllNamespaces: allNamespaces,
		// Command keeps it from being a `kx get pods` listing, which it is
		// not: top omits pods no metrics have arrived for and orders by
		// usage, so the two hold different resources in a different order.
		// It is also what a refresh runs again — kx top, not kx get pods.
		Query: &state.Query{
			Resource: "pods", Args: recorded, Match: matchOf(filterTerm), Command: state.CommandTop,
			Sort: c.Sort, Limit: c.Limit,
		},
	}); err != nil {
		return index.Table{}, "", err
	}
	return indexed, namespace, nil
}

// topListing runs kx top's listing, of pods or of nodes, and returns it with
// the label and scope its caption takes: "all namespaces" for an -A listing,
// which spanning then reports. Shared by the command and by a refresh, so a
// stale kx top listing is listed again exactly as it was — in the namespace
// it was taken in, which a refresh passes as scope (TopCommand.Scope).
func topListing(
	services Services, nodes bool, match string, rest []string, noLimits bool, scope, sort string,
	limit int,
) (table index.Table, label, namespace string, spanning bool, err error) {
	command := TopCommand{
		Kubectl: services.Kubectl, State: services.State, Index: services.Index, Scope: scope, Sort: sort,
		Limit: limit,
	}
	if nodes {
		table, namespace, err = command.ExecuteNodes(match, rest)
		return table, "nodes", namespace, false, err
	}
	spanning = allNamespaces(rest)
	table, namespace, err = command.Execute(match, rest, noLimits)
	if spanning {
		// Matches kx get -A's own caption override (getbody.go): many
		// namespaces span the listing, so there is no single one to name.
		namespace = render.AllNamespaces
	}
	return table, "pods", namespace, spanning, err
}

// ExecuteNodes lists node CPU/memory usage, indexed like kx get nodes.
//
// Unlike Execute (pods), there is no limits lookup: kubectl top nodes
// already reports CPU(%)/MEMORY(%) against node capacity natively, so this
// only has to relabel those columns to kx's own CPU%/MEM% naming (values
// untouched) — see relabelPercentColumns — so the existing IndexedTable
// coloring, which keys off those exact header names, applies for free.
func (c TopCommand) ExecuteNodes(
	filterTerm string, extraArgs []string,
) (table index.Table, namespace string, err error) {
	keys, err := sortKeysOf(c.Sort)
	if err != nil {
		return index.Table{}, "", err
	}
	// Another cluster's nodes print unnumbered and unsaved; see Execute.
	crossCluster := clusterFlagIn(extraArgs) != ""
	if !crossCluster {
		if err := c.EnsureAvailable(); err != nil {
			return index.Table{}, "", err
		}
	}
	kubectlArgs, headerless := withheldNoHeaders(extraArgs, filterTerm)
	output, err := c.Kubectl.Run(append([]string{"top", "nodes"}, kubectlArgs...))
	if err != nil {
		return index.Table{}, "", err
	}
	if crossCluster {
		table, err := unnumberedListing(output, filterTerm, extraArgs, headerless, keys, c.Limit)
		return table, "", err
	}
	// No namespace, and not the caller's current one: a Node is cluster-scoped.
	// This is the rule #271 gave kx get nodes, and kx top nodes is the other way
	// a Node gets an index — the two must agree, since kx diag says they are
	// interchangeable. Stamping "prod" on here captioned the listing
	// "Nodes · prod · 3 items", and then cost more than a caption: Gather was
	// handed that namespace and filtered the node's warning events down to it,
	// finding none, because node events live in default.
	headers, rows, _ := index.ParseTable(output)
	// Empty output is a listing that found nothing and is saved; anything else
	// kx cannot number prints as-is. See Execute.
	if headerless {
		listing, _ := index.ParseListing(output)
		return headerlessRows(listing, filterTerm), namespace, nil
	}
	if headers == nil && strings.TrimSpace(output) != "" {
		// A term cannot narrow what kx cannot read (narrowText), and is
		// refused rather than printed past: kx top --no-headers -m web
		// listed every pod. --no-headers is the exception and never reaches
		// here with a term — it is withheld from the kubectl call so the
		// header comes back to narrow by, and dropped on the way out.
		if _, err := narrowText(output, filterTerm, extraArgs); err != nil {
			return index.Table{}, "", err
		}
		if err := unlimitableError(output, c.Limit); err != nil {
			return index.Table{}, "", err
		}
		raw := c.Index.Add(output)
		raw.Unnumbered = true
		return raw, namespace, nil
	}
	if filterTerm != "" {
		rows = index.FilterRows(headers, rows, filterTerm)
	}
	headers = relabelPercentColumns(headers)
	// After the relabel: a key names a column as the table prints it, and
	// this table prints MEM%, which keys to "mem%", not kubectl's MEMORY(%).
	// Another cluster's table prints kubectl's headers, so its key is
	// "memory%".
	if rows, err = index.SortRows(headers, rows, keys); err != nil {
		return index.Table{}, "", sortError(err)
	}
	rows, of := limitedRows(rows, c.Limit)

	indexed := c.Index.AddRows(headers, rows)
	indexed.Of = of
	indexed.Match = filterTerm
	// Saved even when nothing was listed; see Execute above.
	if extraArgs == nil {
		extraArgs = []string{}
	}
	if err := c.State.Save(state.State{
		Resources: resourcesFrom(indexed.Entries, kinds.Node),
		Columns:   listingColumns(indexed),
		Namespace: namespace,
		// Carrying the command that produced it, for the same reasons
		// Execute's entry does.
		Query: &state.Query{
			Resource: "nodes", Args: extraArgs, Match: matchOf(filterTerm), Command: state.CommandTop,
			Sort: c.Sort, Limit: c.Limit,
		},
	}); err != nil {
		return index.Table{}, "", err
	}
	return indexed, namespace, nil
}

// relabelPercentColumns renames kubectl top nodes' native CPU(%)/MEMORY(%)
// columns to kx's own CPU%/MEM% naming. Values are untouched — this is a
// header rewrite only, so the existing render.UsageStyle-driven coloring in
// IndexedTable (which looks up cells by the exact header names "CPU%"/
// "MEM%") applies to nodes without any new coloring code.
//
// kubectl before 1.32 heads them CPU% and MEMORY%. Its MEMORY% left as it
// was keyed to "memory%", so the documented --sort mem% was refused there.
func relabelPercentColumns(headers []string) []string {
	cpuCol := index.ColumnIndex(headers, "CPU(%)")
	memCol := index.ColumnIndex(headers, "MEMORY(%)")
	if memCol < 0 {
		memCol = index.ColumnIndex(headers, "MEMORY%")
	}
	if cpuCol < 0 && memCol < 0 {
		return headers
	}
	relabeled := append([]string{}, headers...)
	if cpuCol >= 0 {
		relabeled[cpuCol] = "CPU%"
	}
	if memCol >= 0 {
		relabeled[memCol] = "MEM%"
	}
	return relabeled
}

// withUsagePercentages appends CPU%/MEM% columns computed against each
// pod's limits. When allNamespaces, rows are keyed by their own NAMESPACE
// column (present in kubectl top pods -A's own output) rather than the
// single namespace passed in — pod names collide across namespaces, so a
// bare-name key would silently give two different pods' rows the same
// limit.
func (c TopCommand) withUsagePercentages(
	headers []string, rows [][]string, namespace string, allNamespaces bool,
) ([]string, [][]string, error) {
	nameIdx := index.ColumnIndex(headers, "NAME")
	cpuCol := index.ColumnIndex(headers, "CPU(cores)")
	memCol := index.ColumnIndex(headers, "MEMORY(bytes)")
	if nameIdx < 0 || cpuCol < 0 || memCol < 0 {
		return headers, rows, nil
	}
	namespaceIdx := index.ColumnIndex(headers, "NAMESPACE")

	limits, err := c.podLimits(namespace, allNamespaces)
	if err != nil {
		return nil, nil, err
	}

	widened := make([][]string, 0, len(rows))
	for _, row := range rows {
		rowNamespace := namespace
		if namespaceIdx >= 0 {
			rowNamespace = row[namespaceIdx]
		}
		limit := limits[rowNamespace+"/"+row[nameIdx]]
		widened = append(widened, append(append([]string{}, row...),
			percentCell(row[cpuCol], limit.CPU),
			percentCell(row[memCol], limit.Memory),
		))
	}
	return append(append([]string{}, headers...), "CPU%", "MEM%"), widened, nil
}

// podLimit is a pod's summed limits. A nil quantity means the limit is
// undefined for that resource.
type podLimit struct {
	CPU    *resource.Quantity
	Memory *resource.Quantity
}

// podLimits sums each resource's limit across a pod's containers, matching
// how `kubectl top pods` aggregates usage to the pod level, for one
// namespace or (allNamespaces) the whole cluster. Keyed by
// "namespace/name" in both cases — pod names alone collide across
// namespaces, so a single shared key shape (rather than a bare-name map
// for the single-namespace case and a different one for -A) is what lets
// withUsagePercentages use one lookup expression regardless of scope.
//
// A container missing a limit makes that resource undefined for the whole pod:
// a percentage against a partial denominator would read as healthy headroom
// when it is nothing of the sort.
func (c TopCommand) podLimits(namespace string, allNamespaces bool) (map[string]podLimit, error) {
	args := []string{"get", "pods"}
	if allNamespaces {
		args = append(args, "-A")
	} else {
		args = append(args, "-n", namespace)
	}
	args = append(args, "-o", "json")
	raw, err := c.Kubectl.Run(args)
	if err != nil {
		return nil, err
	}

	var list struct {
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				Containers []struct {
					Resources struct {
						Limits map[string]string `json:"limits"`
					} `json:"resources"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}

	limits := make(map[string]podLimit, len(list.Items))
	for _, item := range list.Items {
		if len(item.Spec.Containers) == 0 {
			continue
		}
		cpuTotal := resource.NewQuantity(0, resource.DecimalSI)
		memTotal := resource.NewQuantity(0, resource.BinarySI)
		cpuDefined, memDefined := true, true
		for _, container := range item.Spec.Containers {
			if value, ok := container.Resources.Limits["cpu"]; ok {
				if quantity, err := resource.ParseQuantity(value); err == nil {
					cpuTotal.Add(quantity)
				}
			} else {
				cpuDefined = false
			}
			if value, ok := container.Resources.Limits["memory"]; ok {
				if quantity, err := resource.ParseQuantity(value); err == nil {
					memTotal.Add(quantity)
				}
			} else {
				memDefined = false
			}
		}
		entry := podLimit{}
		if cpuDefined {
			entry.CPU = cpuTotal
		}
		if memDefined {
			entry.Memory = memTotal
		}
		limits[item.Metadata.Namespace+"/"+item.Metadata.Name] = entry
	}
	return limits, nil
}

// percentCell renders usage as a percentage of a limit, or an em dash when
// there is no limit to measure against.
//
// usage is a cell of kubectl top's table, so it is already rounded — CPU up
// to a millicore, memory down to a mebibyte — and the division below
// truncates once more. 39532Ki of a 50Mi limit is 77.2%; kubectl prints 38Mi
// and this returns 76%. kx diag, which reads the metrics API, says 77%. The
// help text says so (topRoundingLong) rather than this reading the API too.
func percentCell(usage string, limit *resource.Quantity) string {
	if limit == nil || limit.IsZero() {
		return "—"
	}
	quantity, err := resource.ParseQuantity(usage)
	if err != nil {
		return "—"
	}
	// Compared as scaled integers: milli-CPU keeps sub-core usage from
	// truncating to zero, and byte counts are exact at that scale.
	used := quantity.ScaledValue(resource.Milli)
	total := limit.ScaledValue(resource.Milli)
	if total == 0 {
		return "—"
	}
	return strconv.Itoa(int(used*100/total)) + "%"
}

// topPageRows re-parses the already-indexed (and, for nodes, relabeled)
// table text into page rows for --html. There is no richer domain struct
// behind a top listing the way diagnostics.Report/scanner.ImageScan back
// diag/scan's pages — this table text already is the whole of the data —
// so this builds web.TopRow directly rather than converting from some
// intermediate type. Degrades gracefully when a column is absent (a
// --no-limits listing has no CPU%/MEM% columns): that column's TopRow
// fields stay at their zero value, which the template/grid render as
// blank/"—".
func topPageRows(indexed index.Table) []web.TopRow {
	if !indexed.Indexable() {
		return nil
	}
	headers, rows := indexed.Headers, indexed.Rows
	nameIdx := index.ColumnIndex(headers, "NAME")
	if nameIdx < 0 {
		return nil
	}
	// The column an index resolves through, as the numbering read it: POD
	// under --containers, where NAME is the container. Read off NAME alone,
	// a document named the container and never the pod its index resolves
	// to, nor the pod --match had matched.
	podIdx := -1
	if resourceIdx := index.ResourceColumn(headers); resourceIdx != nameIdx {
		podIdx = resourceIdx
	}
	indexIdx := index.ColumnIndex(headers, "X")
	namespaceIdx := index.ColumnIndex(headers, "NAMESPACE")
	cpuIdx := index.ColumnIndex(headers, "CPU(cores)")
	memIdx := index.ColumnIndex(headers, "MEMORY(bytes)")
	cpuPctIdx := index.ColumnIndex(headers, "CPU%")
	memPctIdx := index.ColumnIndex(headers, "MEM%")

	pageRows := make([]web.TopRow, len(rows))
	for i, row := range rows {
		pageRow := web.TopRow{Name: row[nameIdx]}
		if podIdx >= 0 {
			pageRow.Pod = row[podIdx]
		}
		if indexIdx >= 0 {
			if n, err := strconv.Atoi(row[indexIdx]); err == nil {
				pageRow.Index = n
			}
		}
		if namespaceIdx >= 0 {
			pageRow.Namespace = row[namespaceIdx]
		}
		if cpuIdx >= 0 {
			pageRow.CPU = row[cpuIdx]
		}
		if memIdx >= 0 {
			pageRow.Memory = row[memIdx]
		}
		if cpuPctIdx >= 0 {
			pageRow.CPUPct = usageCell(row[cpuPctIdx], "cpu")
		}
		if memPctIdx >= 0 {
			pageRow.MemPct = usageCell(row[memPctIdx], "memory")
		}
		pageRows[i] = pageRow
	}
	return pageRows
}

// usageCell parses a "NN%" cell (or "—" for unknown) into a page-ready
// Usage, reusing web.NewUsage's classification so there is one coloring
// rule, not a second one duplicated here.
func usageCell(cell, kind string) web.Usage {
	pct, err := strconv.Atoi(strings.TrimSuffix(cell, "%"))
	if err != nil {
		return web.Usage{}
	}
	return web.NewUsage(pct, kind)
}
