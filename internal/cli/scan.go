package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/jzills/kx/internal/index"
	"github.com/jzills/kx/internal/kinds"
	"github.com/jzills/kx/internal/kubectl"
	"github.com/jzills/kx/internal/render"
	"github.com/jzills/kx/internal/scanner"
	"github.com/jzills/kx/internal/state"
	"github.com/jzills/kx/internal/web"
	"github.com/spf13/cobra"
)

var scannableKinds = kinds.Set{
	kinds.Pod, kinds.Deployment, kinds.ReplicaSet,
	kinds.StatefulSet, kinds.DaemonSet, kinds.Job, kinds.CronJob,
}

// namespaceScanKinds are the workload kinds swept for a namespace-level scan,
// as a single kubectl selector.
const namespaceScanKinds = "deployments,statefulsets,daemonsets,cronjobs,jobs,pods"

// scanScope is the namespace selection for a sweep: one namespace, or all of
// them. The kubectl selector and the banner label have to agree about the
// scope, so they live together rather than being rebuilt at each call site.
//
// An empty Namespace does not mean "all" — client-go spells it that way and
// diag's Sweep relies on it, but here the whole bug being fixed is a scope
// that was wrong silently, so the choice is explicit.
type scanScope struct {
	Namespace string
	All       bool
	// Match narrows the sweep to the workloads whose name contains it,
	// case-insensitively — kx scan -m. Empty sweeps everything.
	Match string
}

func (s scanScope) selector() []string {
	if s.All {
		return []string{"--all-namespaces"}
	}
	return []string{"-n", s.Namespace}
}

// label is the banner's scope text, matching what kx get -A prints.
func (s scanScope) label() string {
	if s.All {
		return render.AllNamespaces
	}
	return s.Namespace
}

// ScanCommand resolves container images and hands them to a scanner.
type ScanCommand struct {
	Kubectl kubectl.Service
	State   IndexResolver
	Scanner scanner.Service
	Status  func(string) func()
}

// Execute resolves the unique images of one indexed workload.
func (c ScanCommand) Execute(ref state.Ref, engine string) ([]string, error) {
	name, namespace, kind, err := c.State.Resolve(ref)
	if err != nil {
		return nil, err
	}
	return c.ExecuteResource(kind, name, namespace, engine)
}

// ExecuteResource resolves the unique images of one workload named directly,
// with no index or Ref to resolve — the MCP server's entry point, mirroring
// DiagnosticCommand.ExecuteResource.
func (c ScanCommand) ExecuteResource(kind kinds.Kind, name, namespace, engine string) ([]string, error) {
	if !scannableKinds.Has(kind) {
		return nil, unsupportedKindError("scan", kind, scannableKinds)
	}
	// Validate the engine and its availability before hitting the cluster, so a
	// typo or a missing scanner fails fast with one clear message rather than
	// once per image.
	if _, err := c.EnsureAvailable(engine); err != nil {
		return nil, err
	}

	stop := c.Status("resolving images")
	raw, err := c.Kubectl.Run([]string{"get", string(kind), name, "-n", namespace, "-o", "json"})
	stop()
	if err != nil {
		return nil, err
	}

	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &object); err != nil {
		return nil, err
	}
	images := dedupe(imagesOf(object))
	if len(images) == 0 {
		return nil, fmt.Errorf("No container images found for %s/%s.", kind, name)
	}
	return images, nil
}

// Collect resolves the unique images across every workload in scope. A scope
// with no workloads is not an error — it means nothing to scan, the same way
// kx diag treats a namespace sweep that finds nothing to check: the caller
// renders a zero-count summary rather than kx exiting on a namespace that
// simply has no workloads in it yet.
func (c ScanCommand) Collect(scope scanScope, engine string) ([]string, error) {
	if _, err := c.EnsureAvailable(engine); err != nil {
		return nil, err
	}

	stop := c.Status("resolving images in " + scope.label())
	listed := namespaceScanKinds
	if scope.Match != "" {
		// Listed to reach a pod's Deployment, which a term is matched against
		// (see workloadNames) — never scanned themselves: one left from a
		// rollout holds the images its Deployment has moved on from.
		listed += ",replicasets"
	}
	args := []string{"get", listed}
	args = append(args, scope.selector()...)
	args = append(args, "-o", "json")
	raw, err := c.Kubectl.Run(args)
	stop()
	if err != nil {
		return nil, err
	}

	var list struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(raw), &list); err != nil {
		return nil, err
	}
	var images []string
	matches := index.NameMatcher(scope.Match)
	workloads := workloadNames(list.Items)
	for i, item := range list.Items {
		// Before the images are read, so a workload the term leaves out
		// never costs a scanner run.
		if !matches(workloads[i]) || kindOf(item) == string(kinds.ReplicaSet) {
			continue
		}
		images = append(images, imagesOf(item)...)
	}
	return dedupe(images), nil
}

// listedObject is what Collect reads off an item's metadata to place it.
type listedObject struct {
	Name   string `json:"name"`
	UID    string `json:"uid"`
	Owners []struct {
		UID        string `json:"uid"`
		Controller *bool  `json:"controller"`
	} `json:"ownerReferences"`
}

// workloadNames gives each listed item the name of the workload it belongs
// to: its controller's, and that one's, as far up as the list goes — a pod's
// ReplicaSet's Deployment — or its own when nothing listed owns it.
//
// What a --match term is matched against, as kx tree -m matches the roots of
// a walk. Matched against every name kubectl lists, a term found the
// generated ones too: "db" is in the pod web-7fdb9-dbx2k, which pulled web's
// images into a sweep of db.
func workloadNames(items []map[string]json.RawMessage) []string {
	objects := make([]listedObject, len(items))
	byUID := make(map[string]int, len(items))
	for i, item := range items {
		_ = json.Unmarshal(item["metadata"], &objects[i])
		if objects[i].UID != "" {
			byUID[objects[i].UID] = i
		}
	}
	names := make([]string, len(items))
	for i := range items {
		at := i
		// Bounded by the list, so owners that name each other cannot loop.
		for range items {
			owner, listed := byUID[controllerOf(objects[at])]
			if !listed || owner == at {
				break
			}
			at = owner
		}
		names[i] = objects[at].Name
	}
	return names
}

// controllerOf is the UID of the owner that controls object, empty for none.
func controllerOf(object listedObject) string {
	for _, owner := range object.Owners {
		if owner.Controller != nil && *owner.Controller {
			return owner.UID
		}
	}
	return ""
}

// EnsureAvailable resolves the engine and confirms the scanner is installed, so
// the failure is reported once with a fix rather than per image.
func (c ScanCommand) EnsureAvailable(name string) (scanner.Engine, error) {
	engine, err := scanner.GetEngine(name)
	if err != nil {
		return nil, err
	}
	code, err := c.Scanner.Probe(engine.PreflightArgv())
	// An absent binary and a preflight that runs and fails are the same
	// condition to a user — the scanner isn't usable — and the engine's own
	// message is the only one that names the CLI and where to get it. Routing
	// the absent case here as well is what makes every engine report the way
	// Docker Scout always has: its preflight runs `docker`, which is present
	// and merely answers "unknown command", so it never took the other path.
	var notFound scanner.NotFoundError
	if err != nil && !errors.As(err, &notFound) {
		return nil, err
	}
	if err != nil || code != 0 {
		return nil, fmt.Errorf("%s", engine.UnavailableMessage())
	}
	return engine, nil
}

// ScanImage streams the scanner's own report for one image.
func (c ScanCommand) ScanImage(engineName, image string, extra []string) (int, error) {
	engine, err := scanner.GetEngine(engineName)
	if err != nil {
		return 1, err
	}
	if err := imageReferenceError(engine.Name(), image); err != nil {
		return 1, err
	}
	return c.Scanner.Scan(engine.PassthroughArgv(image, extra))
}

// scanWorkers bounds how many scanners run at once.
//
// Two, and deliberately not one per CPU. A scanner unpacks an image and walks
// every package in it, so what limits it is memory, not cores: Grype peaks
// around 325MB of RSS per image. Measured on a 16-core machine with 7GB of RAM,
// sweeping this project's test namespace with Grype:
//
//	workers   round 1   round 2
//	      1       58s       13s
//	      2        6s        6s
//	      4        7s       16s
//
// Four is faster than serial when there is memory to spare and slower than
// serial when there is not — 1.3GB of scanners on a box with 2GB free spends
// the difference in reclaim. Two beat both, consistently, and it is the number
// that degrades gracefully on a machine smaller than the one it was tuned on.
// The measurements are noisy (serial ranged 13s to 58s across identical runs)
// but the ordering held.
//
// Fixed rather than a flag because nobody has needed to tune it; a knob can be
// added when someone does.
const scanWorkers = 2

// Summarize scans each image and rolls the results into severity counts.
//
// Images are scanned concurrently: a sweep is almost entirely spent waiting on
// a scanner, and doing them one at a time made a real cluster's worth of images
// a minutes-long wait for work that overlaps freely. Results are written by
// position rather than appended, so the rows come back in the order the images
// were resolved in whatever order the scans finish — the table is indexed by
// position, and callers pin that order.
//
// onScanned, if given, is called once per image as it completes, from the
// scanning goroutine — it is what turns the spinner into a count, and must be
// safe to call concurrently.
//
// A scanner failure is recorded on its row rather than aborting: one unpullable
// image shouldn't cost the results for every other image in the namespace. A
// failure that is not the scanner's exit code — the binary missing — still
// aborts, reporting the earliest image's error, which is the one the serial
// version stopped on.
func (c ScanCommand) Summarize(
	engineName string, images []string, onScanned func(),
) ([]scanner.ImageScan, error) {
	return c.SummarizeContext(context.Background(), engineName, images, onScanned)
}

// SummarizeContext is Summarize, stopped by ctx: once it is done no further
// image is handed to a worker, the scans already running are waited for —
// the scanner service has no way to kill one, and returning early would free
// the caller to start more scans on top of them — and ctx's error is
// returned in place of the rows.
func (c ScanCommand) SummarizeContext(
	ctx context.Context, engineName string, images []string, onScanned func(),
) ([]scanner.ImageScan, error) {
	engine, err := scanner.GetEngine(engineName)
	if err != nil {
		return nil, err
	}

	rows := make([]scanner.ImageScan, len(images))
	failures := make([]error, len(images))

	// A fixed pool draining a channel of positions, rather than a goroutine per
	// image parked on a semaphore. The bound is scanWorkers either way, but a
	// namespace sweep resolves hundreds of unique images, and the semaphore
	// shape launched a goroutine for every one of them — all but two spending
	// the whole sweep blocked on a slot, for nothing. Making the pool the
	// structure also means the bound is not something each goroutine has to
	// remember to take.
	positions := make(chan int)
	var group sync.WaitGroup
	for range min(scanWorkers, len(images)) {
		group.Add(1)
		go func() {
			defer group.Done()
			for position := range positions {
				// Each position is handled by exactly one worker, so the two
				// slices are written without overlap and neither needs a lock.
				rows[position], failures[position] = c.scanImage(engine, images[position])
				if onScanned != nil {
					onScanned()
				}
			}
		}()
	}
dispatch:
	for position := range images {
		// Checked first as well: when a worker is free and ctx is done, the
		// select below would pick between them at random.
		if ctx.Err() != nil {
			break
		}
		select {
		case positions <- position:
		case <-ctx.Done():
			break dispatch
		}
	}
	close(positions)
	group.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// In order, so the reported failure is the same one a serial sweep would
	// have stopped on rather than whichever goroutine happened to finish first.
	for _, failure := range failures {
		if failure != nil {
			return nil, failure
		}
	}
	return rows, nil
}

// scanImage is one image's scan. The error return is reserved for a failure
// that is not the scanner's own verdict; anything the scanner reported lands on
// the row.
//
// A flag-shaped image reference (see imageReferenceError) is refused on its
// row rather than scanned: the API server only rejects whitespace, so an
// image of "--output=/home/u/.bashrc" would otherwise reach the scanner as a
// flag and write a file on the machine running kx. The sweep goes on.
func (c ScanCommand) scanImage(engine scanner.Engine, image string) (scanner.ImageScan, error) {
	if err := imageReferenceError(engine.Name(), image); err != nil {
		return scanner.ImageScan{Image: image, Error: err.Error()}, nil
	}
	stdout, stderr, code, err := c.Scanner.Capture(engine.SummaryArgv(image))
	if err != nil {
		return scanner.ImageScan{}, err
	}
	if code != 0 {
		return scanner.ImageScan{Image: image, Error: failureReason(stderr)}, nil
	}
	findings, err := engine.ParseFindings(stdout)
	if err != nil {
		return scanner.ImageScan{Image: image, Error: "unparseable output"}, nil
	}
	return scanner.ImageScan{
		Image:    image,
		Counts:   scanner.CountBySeverity(findings),
		Findings: findings,
	}, nil
}

// grypeSources are the scheme prefixes grype reads as "scan this source"
// rather than as part of an image name: its dir:, file:, sbom: and archive
// sources, and its registry:, docker: and podman: selectors. dir:/ would have
// grype catalog the machine running kx.
//
// Grype's alone. Trivy and scout take registry:2 and docker:24-dind — both
// official images — as the image references they are, so refusing these
// names for every engine would stop them scanning real workloads. Scout's
// own sources (fs://, archive://, local://…) all need "://", which is refused
// for every engine.
//
// Matched against the text before the first ':', lowercased. A real
// reference never has one of these there under grype: grype would read it as
// a source selector and scan something other than the image the pod runs.
var grypeSources = map[string]bool{
	"dir": true, "file": true, "sbom": true, "docker-archive": true,
	"oci-archive": true, "oci-dir": true, "singularity": true,
	"registry": true, "docker": true, "podman": true,
}

// imageReferenceError refuses an image reference the named engine would read
// as something other than an image: a flag, or a source scheme. Every engine
// puts the image last in argv with no "--" before it (not every scanner
// honors one), and the reference comes from a pod spec anyone who can create
// a workload wrote — so it is checked here, on kx's side, before it goes near
// a command line.
//
// A leading '-' and a "://" are refused for every engine: no real reference
// has either. Grype's source-scheme prefixes are refused only for grype.
func imageReferenceError(engineName, image string) error {
	if strings.HasPrefix(image, "-") {
		return fmt.Errorf(
			"'%s' is not an image reference — it starts with '-', which a scanner would read as a flag.",
			image)
	}
	source := ""
	if scheme, _, found := strings.Cut(image, "://"); found {
		source = scheme + "://"
	} else if scheme, _, found := strings.Cut(image, ":"); found &&
		engineName == (scanner.Grype{}).Name() && grypeSources[strings.ToLower(scheme)] {
		source = scheme + ":"
	}
	if source != "" {
		return fmt.Errorf(
			"'%s' is not an image reference — it names the scanner source '%s', which would scan something other than an image.",
			image, source)
	}
	return nil
}

// ansiEscape matches the CSI sequences a scanner uses to color its own
// output. Grype colors stderr; its reset lands mid-cell in kx's summary
// table, ending kx's styling early and printing the escape's tail as text.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)

// scoutLoginPrompt opens Docker Scout's refusal to scan without a Docker
// login. Scout follows it with a paragraph on creating an account and ends on
// "You can also log in using Docker Desktop.", so the last line of this one
// failure is an aside that names neither the problem nor the usual way out.
const scoutLoginPrompt = "Log in with your Docker ID"

const scoutLoginReason = "Docker Scout needs a Docker login — run 'docker login'."

// failureReason is what a row says about a scan that exited non-zero: the
// scanner's last line, except where a scanner is known to put its reason
// somewhere else.
func failureReason(stderr string) string {
	if strings.Contains(stderr, scoutLoginPrompt) {
		return scoutLoginReason
	}
	return lastLine(stderr)
}

// lastLine is the most specific part of a scanner's error output; the earlier
// lines are usually progress noise.
//
// Styling is stripped rather than preserved: the string is bound for a cell kx
// styles itself, and a scanner's own colors cannot know what they are landing
// in. A line that was nothing but escapes is treated as empty, so the fallback
// covers it instead of a cell rendering blank.
func lastLine(text string) string {
	var last string
	for _, line := range strings.Split(text, "\n") {
		if trimmed := strings.TrimSpace(ansiEscape.ReplaceAllString(line, "")); trimmed != "" {
			last = trimmed
		}
	}
	if last == "" {
		return "scan failed"
	}
	return last
}

// imagesOf reads the container images out of any workload's PodSpec.
func imagesOf(object map[string]json.RawMessage) []string {
	spec := podSpec(object)
	var images []string
	// Init containers first, matching the order they run in.
	for _, group := range []string{"initContainers", "containers"} {
		var containers []struct {
			Image string `json:"image"`
		}
		if raw, ok := spec[group]; ok {
			_ = json.Unmarshal(raw, &containers)
		}
		for _, container := range containers {
			if container.Image != "" {
				images = append(images, container.Image)
			}
		}
	}
	return images
}

// podSpec locates the PodSpec for any workload kind.
//
// Deployments, StatefulSets, DaemonSets, Jobs and ReplicaSets carry it under
// spec.template.spec; a CronJob nests it one level deeper under
// spec.jobTemplate.spec.template.spec; a bare Pod is spec itself.
func podSpec(object map[string]json.RawMessage) map[string]json.RawMessage {
	spec := decodeObject(object["spec"])
	if kindOf(object) == string(kinds.CronJob) {
		jobTemplate := decodeObject(spec["jobTemplate"])
		jobSpec := decodeObject(jobTemplate["spec"])
		template := decodeObject(jobSpec["template"])
		return decodeObject(template["spec"])
	}
	if template, ok := spec["template"]; ok {
		return decodeObject(decodeObject(template)["spec"])
	}
	return spec
}

func kindOf(object map[string]json.RawMessage) string {
	var kind string
	if raw, ok := object["kind"]; ok {
		_ = json.Unmarshal(raw, &kind)
	}
	return kind
}

func decodeObject(raw json.RawMessage) map[string]json.RawMessage {
	object := map[string]json.RawMessage{}
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &object)
	}
	return object
}

// dedupe returns the unique images, preserving first-seen order.
func dedupe(images []string) []string {
	seen := map[string]bool{}
	unique := make([]string, 0, len(images))
	for _, image := range images {
		if seen[image] {
			continue
		}
		seen[image] = true
		unique = append(unique, image)
	}
	return unique
}

func imagesNoun(count int) string {
	switch count {
	case 0:
		// Matches the "none found"/"nothing to check" register kx get, kx
		// top, and kx diag use for an empty result, rather than a bare "0
		// images" that reads as silence with a number attached.
		//
		// A sweep emptied by a --match term does not come through here: it
		// keeps "0 images" in the banner and names the term in a row
		// beneath, where the number cannot be read as silence because the
		// next line says why it is zero. See render.EmptyMatch.
		return "no images found"
	case 1:
		return "1 image"
	default:
		return strconv.Itoa(count) + " images"
	}
}

// imagesShownNoun is the banner's count under a --limit: "5 of 40 images"
// when the limit cuts the summary, and the plain count when it does not.
//
// Said in the banner above the table, which is where kx get and kx top
// caption a cut listing ("5 of 42 items"). Said in a caption underneath
// instead, it contradicted the count the banner had already given, in a third
// wording, until the reader reached the last line.
func imagesShownNoun(count, limit int) string {
	if limit == 0 || count <= limit {
		return imagesNoun(count)
	}
	return strconv.Itoa(limit) + " of " + strconv.Itoa(count) + " images"
}

// scanPage builds the HTML page from the same rows the terminal summary
// renders, so the two views cannot drift apart. match is the sweep's --match
// term, empty for none, so a sweep it emptied says so as the terminal does;
// of is how many images a --limit cut the summary down from, zero for none,
// so the page's caption says it was cut as the terminal's banner does.
func scanPage(scope, match string, rows []scanner.ImageScan, of int, meta web.Meta) web.ScanPage {
	return web.ScanPage{Meta: meta, Scope: scope, Match: match, Of: of, Images: rows}
}

// scanSortKeys reads kx scan's --sort against the summary's own columns,
// which are fixed: a column the table lacks is refused before anything is
// scanned, not after every image has been.
func scanSortKeys(spec string) ([]index.SortKey, error) {
	if spec == "" {
		return nil, nil
	}
	keys, err := index.ParseSortKeys(spec)
	if err != nil {
		return nil, sortSpecError(spec)
	}
	if _, err := index.SortRows(render.ScanHeaders(), nil, keys); err != nil {
		return nil, sortError(err)
	}
	return keys, nil
}

// sortScans orders scan rows by keys over the summary's columns, the counts
// as the table prints them: a failed scan's "—" is no count, and sorts last.
// The row's position rides along past the headers, so the rows themselves
// can be put back in the sorted order.
func sortScans(rows []scanner.ImageScan, keys []index.SortKey) []scanner.ImageScan {
	if len(keys) == 0 {
		return rows
	}
	cells := make([][]string, len(rows))
	for i, row := range rows {
		line := []string{row.Image}
		for _, severity := range scanner.Severities {
			if row.Counts == nil {
				line = append(line, "—")
			} else {
				line = append(line, strconv.Itoa(row.Counts[severity]))
			}
		}
		cells[i] = append(line, strconv.Itoa(i))
	}
	// The keys were checked against these headers by scanSortKeys.
	sorted, _ := index.SortRows(render.ScanHeaders(), cells, keys)
	ordered := make([]scanner.ImageScan, len(rows))
	for i, line := range sorted {
		at, _ := strconv.Atoi(line[len(line)-1])
		ordered[i] = rows[at]
	}
	return ordered
}

// scanLimit takes kx scan's --limit off its hand-parsed arguments: zero
// when absent, and refused when it is not a count of 1 or more.
func scanLimit(args []string) (int, []string, error) {
	present := hasFlag(args, "--limit", "")
	text, rest, err := extractString(args, "--limit", "")
	if err != nil || !present {
		return 0, rest, err
	}
	limit, err := strconv.Atoi(text)
	if err != nil {
		return 0, nil, fmt.Errorf("Invalid value for '--limit': '%s' is not a valid int.", text)
	}
	limit, err = limitOf(true, limit)
	return limit, rest, err
}

// limitedScans keeps the summary's first limit images, returning how many it
// had when it cut and zero when it did not.
func limitedScans(rows []scanner.ImageScan, limit int) ([]scanner.ImageScan, int) {
	if limit == 0 || len(rows) <= limit {
		return rows, 0
	}
	return rows[:limit], len(rows)
}

// sweepPageScope captions a namespace sweep's page with the same "Mixed · "
// cross-kind label render.ScopeBanner already printed to the terminal above
// it. scan.gohtml renders Scope verbatim rather than assuming every scan is a
// sweep — an indexed scan's kind is already known, so its own pageScope (built
// separately, where the index branch is handled) never goes through this and
// carries no such label.
func sweepPageScope(scopeLabel string) string {
	return "Mixed · " + scopeLabel
}

func newScanCommand(services Services) *cobra.Command {
	cmd := &cobra.Command{
		Use:        "scan [index] [scanner flags]",
		SuggestFor: []string{"cve", "cves", "vuln", "vulns", "vulnerabilities"},
		Short: "Scan the unique container images of an indexed workload for vulnerabilities, " +
			"or a whole namespace when no index is given (-n to pick one, -A for every " +
			"namespace); prints a severity summary table " +
			"by default, or the raw scanner output with --full. Requires the CLI for the " +
			"selected scan engine (Docker Scout by default; Trivy or Grype via " +
			"--engine — see kx engine).",
		Long: "Resolves the unique container images of a workload and scans each for vulnerabilities, printing a severity summary table.\n\n" +
			"With no index, sweeps every workload in the current namespace, or in the namespace given by -n, or in every namespace with -A; -m narrows the sweep to the workloads whose name matches.\n\n" +
			"Requires the CLI for the selected engine. Docker Scout is the default: https://docs.docker.com/scout/\n" +
			"Trivy is available via --engine trivy: https://trivy.dev/\n" +
			"Grype is available via --engine grype: https://github.com/anchore/grype\n" +
			"Run 'kx engine' to see or change the default.\n\n" +
			"A --sort orders the summary by its columns, IMAGE, CRIT, HIGH, MED, LOW and UNSPEC, " +
			"with a leading - for largest first: --sort -crit,-high puts the most critical images " +
			"first. The order carries into --json and the --html page, and an image that failed " +
			"to scan sorts last.\n\n" +
			"A --limit keeps the first N images of the summary, after --sort orders it: " +
			"kx scan -A --sort -crit,-high --limit 5 is the five most critical. Every image is " +
			"still scanned, and --fail-on still reads them all.",
		Example: "  kx scan\n  kx scan 1\n  kx scan deploy/api -n prod\n  kx scan -n prod\n  kx scan -m api\n  kx scan --sort -crit,-high\n" +
			"  kx scan -A --sort -crit,-high --limit 5\n  kx scan 1 --full\n" +
			"  kx scan --html\n  kx scan -A --json\n" +
			"  kx scan -A --fail-on high --out report.html",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			rest, handled, err := passthrough(cmd, args)
			if err != nil || handled {
				return err
			}
			engine, rest, err := extractString(rest, "--engine", "")
			if err != nil {
				return err
			}
			if engine == "" {
				engine = services.Config.Engine
			}
			full, rest := extractBool(rest, "--full")
			// By presence, as kx get's: `--sort=` names no column. Read after
			// the value is taken, so a --sort with none is refused as one.
			sorted := hasFlag(rest, "--sort", "")
			sortSpec, rest, err := extractString(rest, "--sort", "")
			if err != nil {
				return err
			}
			if sorted && sortSpec == "" {
				return sortSpecError("")
			}
			limit, rest, err := scanLimit(rest)
			if err != nil {
				return err
			}
			html, rest := extractBool(rest, "--html")
			asJSON, rest := extractBool(rest, "--json")
			failOn, rest, err := extractString(rest, "--fail-on", "")
			if err != nil {
				return err
			}
			noOpen, rest := extractBool(rest, "--no-open")
			out, rest, err := extractString(rest, "--out", "")
			if err != nil {
				return err
			}
			hasPort := hasFlag(rest, "--port", "")
			portText, rest, err := extractString(rest, "--port", "")
			if err != nil {
				return err
			}
			port := 0
			if portText != "" {
				if port, err = strconv.Atoi(portText); err != nil {
					return fmt.Errorf(
						"Invalid value for '--port': '%s' is not a valid int.", portText)
				}
			}
			wantsHTML := impliedHTML(html, out)
			if full && wantsHTML {
				return fmt.Errorf(
					"'--full' cannot be combined with '%s' — the HTML report "+
						"already carries every finding.", htmlFlagName(html))
			}
			if asJSON && wantsHTML {
				return fmt.Errorf(
					"'--json' cannot be combined with '%s' — one is for a "+
						"machine and the other for a browser.", htmlFlagName(html))
			}
			if asJSON && full {
				return errors.New(
					"'--json' cannot be combined with '--full' — '--full' streams " +
						"the scanner's own report, which kx does not parse.")
			}
			// Same reason, one step further: a gate needs findings, and --full
			// leaves kx with none to read. Refused rather than quietly ignored,
			// which is what this did — a pipeline that added --full went green
			// whatever the scan turned up, and nothing said the gate had gone.
			if full && failOn != "" {
				return errors.New(
					"'--full' cannot be combined with '--fail-on' — '--full' streams " +
						"the scanner's own report, which kx does not parse, so the " +
						"gate has nothing to read.")
			}
			// The table --sort orders is kx's summary, which --full replaces
			// with the scanner's own report.
			if sortSpec != "" && full {
				return errors.New(
					"'--sort' cannot be combined with '--full' — '--full' streams " +
						"the scanner's own report, which kx does not parse, so there is " +
						"no table to sort.")
			}
			if limit != 0 && full {
				return errors.New(
					"'--limit' cannot be combined with '--full' — '--full' streams " +
						"the scanner's own report, which kx does not parse, so there is " +
						"no table to cut.")
			}
			// Validated up front, as --fail-on is, so a typo fails before any
			// image is scanned. A column the summary lacks is known now too.
			sortKeys, err := scanSortKeys(sortSpec)
			if err != nil {
				return err
			}
			// Validated up front so a typo fails before any image is scanned
			// rather than after every one of them has been.
			if failOn != "" {
				if _, err := scanThresholdBreached(nil, failOn); err != nil {
					return err
				}
			}
			htmlOpts := htmlOptions{Enabled: wantsHTML, Port: port, NoOpen: noOpen, Out: out}
			if err := htmlOpts.validate(hasPort, noOpen); err != nil {
				return err
			}

			// Presence is checked before extractString consumes the flag:
			// `-n ""` is a namespace flag the guards below still have to see,
			// and the returned value alone cannot tell it from an absent one.
			hasNamespace := hasFlag(rest, "--namespace", "-n")
			namespace, rest, err := extractString(rest, "--namespace", "-n")
			if err != nil {
				return err
			}
			all, rest := extractBool(rest, "--all-namespaces", "-A")
			match, rest, err := extractString(rest, "--match", "-m")
			if err != nil {
				return err
			}
			hasContext := hasFlag(rest, "--context", "")
			context, rest, err := extractString(rest, "--context", "")
			if err != nil {
				return err
			}
			if hasNamespace && all {
				return errors.New(
					"'--all-namespaces' and '--namespace' cannot be combined.")
			}

			// --context reaches a kind/name target's cluster; an index
			// carries its own, and a sweep would number another cluster's
			// rows here.
			services := services.forCluster(targetArgv("", context))
			command := ScanCommand{
				Kubectl: services.Kubectl,
				State:   services.State,
				Scanner: services.scannerService(),
				Status:  render.Status,
			}

			// A leading index selects one workload; without it the whole
			// namespace is swept. Anything after belongs to the scanner.
			indexArgs, extra := splitLeadingTargets(rest)
			// Scanner flags start with a dash, so a bare non-numeric first
			// argument is a mistyped index. Sweeping the namespace instead
			// would ignore what was typed and act on something else — and
			// outside --full the stray argument is dropped entirely.
			if len(indexArgs) == 0 && len(extra) > 0 && !strings.HasPrefix(extra[0], "-") {
				return fmt.Errorf(
					"Invalid value for 'index': '%s' is not a valid int.", extra[0])
			}
			// An index already carries the namespace it was listed from, so a
			// scope flag next to one is a contradiction rather than a refinement.
			scopeFlag := ""
			if hasNamespace {
				scopeFlag = "--namespace"
			}
			if all {
				scopeFlag = "--all-namespaces"
			}
			// A kind/name takes its namespace from -n, as kubectl's would; -A
			// is still refused beside it.
			if err := refuseContextFlag(hasContext, indexArgs); err != nil {
				return err
			}
			typed := len(indexArgs) > 0 && typedShaped(indexArgs[0])
			if len(indexArgs) > 0 && scopeFlag != "" && !(typed && scopeFlag == "--namespace") {
				if typed {
					return allNamespacesBesideTypedError(scopeFlag, sweepEverywhereHint)
				}
				return scopeFlagBesideIndexError(scopeFlag, sweepInsteadHint)
			}
			if len(indexArgs) > 0 && match != "" {
				if typed {
					return errMatchBesideTyped
				}
				return errMatchBesideIndex
			}
			// pageScope captions the HTML page. Captured in each branch
			// because an indexed scan is scoped by the workload it resolved
			// rather than by the namespace being swept.
			//
			// pageTitle is the browser tab's name, which wants the bare
			// subject and not the caption's "Mixed" kind label — a tab
			// reading "scan · Mixed · prod" says less than "scan · prod".
			// kx diag titles itself the same way.
			var pageScope, pageTitle, target string
			// subject is what --json says the scan was about. Built beside the
			// page labels rather than derived from them: those are display
			// strings, and the whole point of the struct is that a machine
			// never has to read one.
			var subject scanSubject
			var images []string
			if len(indexArgs) == 0 {
				scope := scanScope{Namespace: namespace, All: all, Match: match}
				if !scope.All && scope.Namespace == "" {
					scope.Namespace = services.Kubectl.CurrentNamespace()
				}
				// Reassigned so the invocation line built below (scopeArgs)
				// names the resolved namespace, not whatever -n was left as —
				// which is empty on the common path where it defaults from
				// the current context. diagnostic.go's namespace resolution
				// does the same (reassigns before building its own
				// invocation line) for the same reason.
				namespace = scope.Namespace
				images, err = command.Collect(scope, engine)
				if err != nil {
					return err
				}
				if !asJSON {
					// A term that matched nothing keeps the count and
					// names the term in a row beneath, so the banner's
					// shape does not change with the result; without a
					// term, "no images found" still stands where the count
					// would, since a bare "0 images" reads as a namespace
					// with nothing running in it. See render.EmptyMatch.
					if match != "" && len(images) == 0 {
						render.EmptyMatch("Mixed", scope.label(), "0 images", match)
					} else {
						render.ScopeBanner("Mixed", scope.label(),
							imagesShownNoun(len(images), limit))
					}
				}
				pageScope = sweepPageScope(scope.label())
				pageTitle = scope.label()
				subject = scanSubject{AllNamespaces: scope.All, Match: match}
				if !scope.All {
					subject.Namespace = scope.Namespace
				}
			} else {
				ref, err := parseTargetArg(services, indexArgs[0], targetArgv(namespace, context))
				if err != nil {
					return err
				}
				name, resourceNamespace, kind, err := services.State.Resolve(ref)
				if err != nil {
					return err
				}
				images, err = command.Execute(ref, engine)
				if err != nil {
					return err
				}
				if !asJSON {
					render.Banner(string(kind), name, resourceNamespace,
						imagesShownNoun(len(images), limit))
				}
				pageScope = string(kind) + "/" + name + " · " + resourceNamespace
				pageTitle = string(kind) + "/" + name
				// As typed, with the namespace and context it was settled
				// in, as diag's and tree's pages name theirs: a kind/name
				// rerun without them scans the current context's namespace.
				target = typedInvocation(indexArgs[0], ref, context)
				subject = scanSubject{Kind: kind, Name: name, Namespace: resourceNamespace}
			}

			if full {
				for position, image := range images {
					if position > 0 {
						render.Raw("")
					}
					render.Section(image)
					// Reported and skipped, as the summary gives it an error
					// row: one hostile pod spec shouldn't end the sweep.
					if err := imageReferenceError(engine, image); err != nil {
						render.Error(err.Error())
						continue
					}
					if _, err := command.ScanImage(engine, image, extra); err != nil {
						return err
					}
				}
				return nil
			}

			advance, stop := render.Progress("scanning", len(images))
			rows, err := command.Summarize(engine, images, advance)
			stop()
			if err != nil {
				return err
			}
			// Sorted once, before any of the three views is built from it, so
			// the table, the document and the page agree.
			rows = sortScans(rows, sortKeys)
			// Cut after the sort, so the images kept are its first; the gate
			// reads every image scanned, a critical one past the cut included.
			scanned := rows
			rows, of := limitedScans(rows, limit)
			if asJSON {
				document, err := scanJSON(subject, rows, of)
				if err != nil {
					return err
				}
				render.Raw(document)
				return scanGate(scanned, failOn)
			}
			// Nothing to summarize: the banner above already said so
			// ("no images found"), matching kx diag's own empty sweep, which
			// prints its caption and no table rather than a header row over
			// nothing.
			if len(rows) > 0 {
				render.ScanSummary(rows)
			}
			// The gate is the tail of every path, not the alternative to one.
			// Publishing a report and failing the build are not in conflict:
			// --html says where the findings go, --fail-on says what they mean.
			if htmlOpts.Enabled {
				scope := scopeArgs(namespace, all)
				if target != "" {
					scope = ""
				}
				meta, err := pageMeta(services.Config.Theme, "scan · "+pageTitle,
					invocation("scan", target, scope,
						matchFlag(match), sortFlag(sortSpec), limitFlag(limit), portFlag(port)))
				if err != nil {
					return err
				}
				page := scanPage(pageScope, match, rows, of, meta)
				page.Sorted = len(sortKeys) > 0
				rendered, err := web.RenderScan(page)
				if err != nil {
					return err
				}
				// After the server stops, so Ctrl-C ends the command with the
				// exit code the scan earned rather than the server's nil.
				if err := deliverPage(cmd.Context(), rendered, htmlOpts); err != nil {
					return err
				}
			}
			return scanGate(scanned, failOn)
		},
	}
	// Registered so they appear in the command's help; parsing is by hand.
	cmd.Flags().String("engine", "",
		"Vulnerability scanner to use; run 'kx engine' to see available engines and the configured default")
	cmd.Flags().Bool("full", false,
		"Stream the scanner's full output instead of the summary table")
	cmd.Flags().String("sort", "",
		"Sort the summary by its columns: '-crit,-high' puts the most critical images first")
	cmd.Flags().Int("limit", 0, "Keep the first N images of the summary, after --sort")
	cmd.Flags().StringP("namespace", "n", "",
		"Namespace to sweep; defaults to the current namespace")
	cmd.Flags().String("context", "", typedContextUsage)
	cmd.Flags().BoolP("all-namespaces", "A", false,
		"Sweep every namespace")
	cmd.Flags().StringP("match", "m", "", matchUsage)
	cmd.Flags().Bool("html", false,
		"Render the report as HTML and serve it in a browser")
	cmd.Flags().Int("port", 0,
		"Port to serve the HTML report on; 0 picks a free one")
	cmd.Flags().Bool("no-open", false,
		"Serve the HTML report without opening a browser")
	cmd.Flags().String("out", "",
		"Write the HTML report to this file instead of serving it in a browser")
	cmd.Flags().Bool("json", false,
		"Print the severity counts and every finding as JSON instead of a table")
	cmd.Flags().String("fail-on", "",
		"Exit 2 when any image carries a vulnerability at this severity or worse "+
			"(critical, high, medium, low)")
	return cmd
}

// scanGate turns a scan into an exit code when --fail-on asked for one.
//
// SilentError because the summary has already been printed: this is the exit
// code, not a second error message.
func scanGate(rows []scanner.ImageScan, failOn string) error {
	if failOn == "" {
		return nil
	}
	breached, err := scanThresholdBreached(rows, failOn)
	if err != nil {
		return err
	}
	if !breached {
		return nil
	}
	return SilentError{Code: findingsExitCode}
}
