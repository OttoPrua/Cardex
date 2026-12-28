package harvest

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/OttoPrua/Cardex/internal/model"
)

const (
	// failureLocateScanLimit is how much untrusted test output is inspected.
	// The rest is ignored. Coordinates never keep the discarded text.
	failureLocateScanLimit = 64 << 10
	failureLocateMaxRaw    = 16
	locatorFileLimit       = 1 << 20
)

// failureLocationRE matches a Go test frame. The message after the frame is not captured.
var failureLocationRE = regexp.MustCompile(`^[ ]*(\S+):(\d+): `)

// FailureLocateRequest asks for coordinates of one acceptance command.
// Enabled is the switch. Harvest does not call LocateFailures, so a zero
// request — and every existing harvest — leaves summaries and prompts unchanged.
type FailureLocateRequest struct {
	Enabled bool
	Bound   model.FailureLocateBound
	// RecordedCandidate is the SHA on the failure record.
	// Empty means the record named none. Any other value must be the bound candidate.
	RecordedCandidate string
	Acceptance        []string
	CheckIndex        int
	Output            string
	Exit              int
	Repo              string
	// BaselineKnown distinguishes a missing baseline from a baseline with no failures.
	BaselineKnown bool
	BaselineNames []string
	// TreeAvailable is false when a temporary integration checkout cannot be
	// reopened. Integration phase then returns no coordinates.
	TreeAvailable bool
}

type rawFail struct {
	importPath string
	test       string
	cite       cite
	order      int
}

type cite struct {
	path string
	line int
	seen bool
	ok   bool
}

type located struct {
	item  model.FailureLocator
	rank  int
	order int
}

type coveredPkg struct {
	importPath string
	rel        string
	field      string
}

// LocateFailures returns verified coordinates, or nil when the log cannot be
// checked. Nil means the caller keeps the existing failure summary.
// The slice has at most three items and no log text, shell command, or assertion.
func LocateFailures(ctx context.Context, req FailureLocateRequest) []model.FailureLocator {
	if ctx == nil || !req.Enabled || req.Exit <= 0 || strings.TrimSpace(req.Repo) == "" {
		return nil
	}
	if !req.Bound.Valid() || len(req.Acceptance) != req.Bound.AcceptanceLen || !req.Bound.AllowsIndex(req.CheckIndex) {
		return nil
	}
	if req.RecordedCandidate != "" && req.RecordedCandidate != req.Bound.CandidateHead {
		return nil
	}
	if req.Bound.Phase == model.FailurePhaseIntegration && !req.TreeAvailable {
		return nil
	}
	command := req.Acceptance[req.CheckIndex]
	if !locatorCommand(command) || !treeMatches(ctx, req) {
		return nil
	}
	module, _ := readModule(req.Repo)
	patterns := goTestPatterns(command)
	named, pkgs, sawNamed := parseLocatorOutput(boundedLog(req.Output))
	if sawNamed {
		pkgs = nil
	}
	if sole, ok := soleCovered(module, patterns); ok {
		for i := range named {
			if named[i].importPath == "" {
				named[i].importPath = sole.importPath
			}
		}
	}
	named = dedupeNamed(named)
	var built []located
	for _, fail := range named {
		item, rank, ok := verifyNamed(req, module, patterns, fail)
		if !ok {
			continue
		}
		built = append(built, located{item: item, rank: rank, order: fail.order})
	}
	if len(built) == 0 {
		for i, pkg := range pkgs {
			item, ok := verifyPackage(req, module, patterns, pkg)
			if !ok {
				continue
			}
			built = append(built, located{item: item, rank: 1, order: i})
		}
	}
	sort.SliceStable(built, func(i, j int) bool {
		if built[i].rank != built[j].rank {
			return built[i].rank < built[j].rank
		}
		return built[i].order < built[j].order
	})
	items := make([]model.FailureLocator, 0, len(built))
	for _, one := range built {
		items = append(items, one.item)
	}
	return model.BindFailureLocators(items, req.Bound)
}

func locatorCommand(command string) bool {
	if command == "" || len(command) > 1024 || strings.IndexFunc(command, unicode.IsControl) >= 0 {
		return false
	}
	return isGoTest(command)
}

func treeMatches(ctx context.Context, req FailureLocateRequest) bool {
	head, err := gitOut(ctx, req.Repo, "rev-parse", "--verify", "HEAD")
	if err != nil || head != req.Bound.TestedHead || !commitKnown(ctx, req.Repo, req.Bound.CandidateHead) {
		return false
	}
	if req.Bound.Phase == model.FailurePhaseIntegration {
		return commitKnown(ctx, req.Repo, req.Bound.IntegrationBase)
	}
	return true
}

func commitKnown(ctx context.Context, repo, id string) bool {
	if !model.ValidFailureCommit(id) {
		return false
	}
	kind, err := gitOut(ctx, repo, "cat-file", "-t", id)
	return err == nil && kind == "commit"
}

func boundedLog(out string) string {
	if len(out) <= failureLocateScanLimit {
		return out
	}
	cut := out[:failureLocateScanLimit]
	if i := strings.LastIndex(cut, "\n"); i >= 0 {
		return cut[:i]
	}
	return ""
}

func verifyNamed(req FailureLocateRequest, module string, patterns []string, fail rawFail) (model.FailureLocator, int, bool) {
	rel, field, ok := covered(module, patterns, fail.importPath)
	if !ok || !model.ValidFailureTest(fail.test) {
		return model.FailureLocator{}, 0, false
	}
	fileRel, start, end, ok := findTestFile(req.Repo, rel, fail.test)
	if !ok {
		return model.FailureLocator{}, 0, false
	}
	item := baseLocator(req, field)
	item.Kind = model.FailureKindGoTest
	item.Test = fail.test
	item.Path = fileRel
	item.Confidence = model.FailureConfidenceTest
	if fail.cite.ok && fail.cite.line >= start && fail.cite.line <= end && citeConfirms(req.Repo, module, rel, fileRel, fail.cite) {
		item.Line = fail.cite.line
		item.Confidence = model.FailureConfidenceLocation
	}
	item.Baseline = baselineOf(fail.importPath, field, fail.test, req.BaselineKnown, req.BaselineNames)
	if !item.Valid(req.Bound) {
		return model.FailureLocator{}, 0, false
	}
	return item, baselineRank(item.Baseline), true
}

func verifyPackage(req FailureLocateRequest, module string, patterns []string, importPath string) (model.FailureLocator, bool) {
	rel, field, ok := covered(module, patterns, importPath)
	if !ok || !packageExists(req.Repo, rel) {
		return model.FailureLocator{}, false
	}
	item := baseLocator(req, field)
	item.Kind = model.FailureKindGoPackage
	item.Confidence = model.FailureConfidencePackage
	item.Baseline = model.FailureBaselineUnknown
	if !item.Valid(req.Bound) {
		return model.FailureLocator{}, false
	}
	return item, true
}

func baseLocator(req FailureLocateRequest, pkg string) model.FailureLocator {
	b := req.Bound
	return model.FailureLocator{
		Version: model.FailureLocatorVersion, Phase: b.Phase,
		SourceCard: b.SourceCard, AttemptID: b.AttemptID,
		CandidateHead: b.CandidateHead, IntegrationBase: b.IntegrationBase, TestedHead: b.TestedHead,
		CheckIndex: req.CheckIndex, Package: pkg, Baseline: model.FailureBaselineUnknown,
	}
}

func baselineOf(importPath, pkgField, test string, known bool, names []string) model.FailureBaseline {
	if !known {
		return model.FailureBaselineUnknown
	}
	keys := []string{importPath + "/" + test}
	if pkgField != "" {
		keys = append(keys, pkgField+"/"+test)
	}
	for _, name := range names {
		for _, key := range keys {
			if name == key || strings.HasPrefix(name, key+"/") {
				return model.FailureBaselineStill
			}
		}
	}
	return model.FailureBaselineNew
}

func baselineRank(b model.FailureBaseline) int {
	switch b {
	case model.FailureBaselineNew:
		return 0
	case model.FailureBaselineStill:
		return 2
	default:
		return 1
	}
}

func covered(module string, patterns []string, importPath string) (string, string, bool) {
	rel, ok := resolveImport(module, importPath)
	if !ok || !matchesPatterns(module, patterns, rel) {
		return "", "", false
	}
	field := "."
	if rel != "." {
		field = "./" + rel
	}
	if !model.ValidFailurePackage(field) {
		return "", "", false
	}
	return rel, field, true
}

func resolveImport(module, importPath string) (string, bool) {
	if !validImportPath(importPath) {
		return "", false
	}
	if module != "" {
		if rel, ok := importRel(module, importPath); ok {
			return rel, true
		}
	}
	if importPath == "." {
		return ".", true
	}
	if model.ValidFailurePath(importPath) {
		return importPath, true
	}
	return "", false
}

func importRel(module, importPath string) (string, bool) {
	if importPath == module {
		return ".", true
	}
	rest, ok := strings.CutPrefix(importPath, module+"/")
	if !ok || rest == "" || hasDotDot(rest) || !model.ValidFailurePath(rest) {
		return "", false
	}
	return rest, true
}

func soleCovered(module string, patterns []string) (coveredPkg, bool) {
	var found []coveredPkg
	for _, pattern := range patterns {
		if isWildcard(pattern) {
			return coveredPkg{}, false
		}
		rel, ok := patternRel(module, pattern)
		if !ok {
			continue
		}
		found = append(found, packageField(module, rel))
	}
	if len(found) != 1 {
		return coveredPkg{}, false
	}
	return found[0], true
}

func packageField(module, rel string) coveredPkg {
	if rel == "." {
		return coveredPkg{importPath: module, rel: ".", field: "."}
	}
	imp := rel
	if module != "" {
		imp = module + "/" + rel
	}
	return coveredPkg{importPath: imp, rel: rel, field: "./" + rel}
}

func isWildcard(pattern string) bool {
	p := strings.TrimPrefix(pattern, "./")
	return pattern == "all" || p == "..." || strings.HasSuffix(p, "/...")
}

func patternRel(module, pattern string) (string, bool) {
	if unsafePattern(pattern) || strings.Contains(pattern, "...") {
		return "", false
	}
	p := strings.TrimPrefix(pattern, "./")
	if p == "." || p == "" {
		return ".", true
	}
	if model.ValidFailurePath(p) {
		return p, true
	}
	if module != "" && p == module {
		return ".", true
	}
	if module != "" {
		if rest, ok := strings.CutPrefix(p, module+"/"); ok && model.ValidFailurePath(rest) {
			return rest, true
		}
	}
	return "", false
}

func matchesPatterns(module string, patterns []string, rel string) bool {
	for _, pattern := range patterns {
		if patternCovers(module, pattern, rel) {
			return true
		}
	}
	return false
}

func patternCovers(module, pattern, rel string) bool {
	if unsafePattern(pattern) {
		return false
	}
	if pattern == "all" {
		return true
	}
	p := strings.TrimPrefix(pattern, "./")
	if p == "." || p == "" {
		return rel == "."
	}
	if p == "..." {
		return true
	}
	if root, ok := strings.CutSuffix(p, "/..."); ok {
		return coversRoot(module, root, rel)
	}
	if p == rel {
		return true
	}
	if module != "" && p == module && rel == "." {
		return true
	}
	if module != "" {
		if rest, ok := strings.CutPrefix(p, module+"/"); ok && rest == rel && model.ValidFailurePath(rest) {
			return true
		}
	}
	return false
}

func coversRoot(module, root, rel string) bool {
	if root == "." || root == "" || root == "..." {
		return true
	}
	if rel == root || strings.HasPrefix(rel, root+"/") {
		return true
	}
	if module != "" && root == module {
		return true
	}
	if module != "" {
		if rest, ok := strings.CutPrefix(root, module+"/"); ok {
			return rel == rest || strings.HasPrefix(rel, rest+"/")
		}
	}
	return false
}

func unsafePattern(pattern string) bool {
	return pattern == "" || hasDotDot(pattern) || strings.ContainsAny(pattern, "\\\r\n:") || strings.ContainsFunc(pattern, unicode.IsControl)
}

func readModule(repo string) (string, bool) {
	file, err := os.Open(filepath.Join(repo, "go.mod"))
	if err != nil {
		return "", false
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, 4096))
	if err != nil {
		return "", false
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "module" {
			mod := strings.Trim(fields[1], `"`)
			if validImportPath(mod) {
				return mod, true
			}
		}
		return "", false
	}
	return "", false
}

func findTestFile(repo, rel, test string) (string, int, int, bool) {
	dir := repo
	if rel != "." {
		dir = filepath.Join(repo, filepath.FromSlash(rel))
	}
	if !insideRepo(repo, dir) {
		return "", 0, 0, false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", 0, 0, false
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			continue
		}
		if !strings.HasSuffix(name, "_test.go") || !model.ValidFailurePath(name) {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.Size() <= 0 || info.Size() > locatorFileLimit {
			continue
		}
		full := filepath.Join(dir, name)
		if !insideRepo(repo, full) {
			continue
		}
		body, err := os.ReadFile(full)
		if err != nil {
			continue
		}
		start, end, ok := funcSpan(body, test)
		if !ok {
			continue
		}
		fileRel := name
		if rel != "." {
			fileRel = rel + "/" + name
		}
		if !model.ValidFailurePath(fileRel) {
			continue
		}
		return fileRel, start, end, true
	}
	return "", 0, 0, false
}

func packageExists(repo, rel string) bool {
	dir := repo
	if rel != "." {
		dir = filepath.Join(repo, filepath.FromSlash(rel))
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || !insideRepo(repo, dir) {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || entry.Type()&os.ModeSymlink != 0 || !entry.Type().IsRegular() {
			continue
		}
		if strings.HasSuffix(name, ".go") && model.ValidFailurePath(name) {
			return true
		}
	}
	return false
}

func insideRepo(repo, full string) bool {
	rel, err := filepath.Rel(filepath.Clean(repo), filepath.Clean(full))
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

func funcSpan(body []byte, name string) (int, int, bool) {
	if !model.ValidFailureTest(name) {
		return 0, 0, false
	}
	lines := bytes.Split(body, []byte("\n"))
	if len(lines) > 0 && len(lines[len(lines)-1]) == 0 {
		lines = lines[:len(lines)-1]
	}
	needle := []byte("func " + name + "(")
	start := -1
	for i, line := range lines {
		if bytes.HasPrefix(line, needle) {
			start = i
			break
		}
	}
	if start < 0 {
		return 0, 0, false
	}
	depth, seen := 0, false
	for i := start; i < len(lines); i++ {
		for _, c := range lines[i] {
			switch c {
			case '{':
				depth++
				seen = true
			case '}':
				if !seen {
					continue
				}
				depth--
				if depth == 0 {
					return start + 1, i + 1, true
				}
			}
		}
	}
	return 0, 0, false
}

func citeConfirms(repo, module, pkgRel, fileRel string, c cite) bool {
	if !c.ok || !citeTokenOK(c.path) {
		return false
	}
	if c.path == fileRel || c.path == pathBase(fileRel) {
		return true
	}
	if pkgRel != "" && pkgRel != "." && model.ValidFailurePath(c.path) && pkgRel+"/"+c.path == fileRel {
		return true
	}
	if module != "" && c.path == module+"/"+fileRel {
		return true
	}
	if strings.HasPrefix(c.path, "/") || filepath.IsAbs(c.path) {
		rel, ok := absInside(repo, c.path)
		return ok && rel == fileRel
	}
	return false
}

func absInside(repo, abs string) (string, bool) {
	if !citeTokenOK(abs) {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(repo), filepath.Clean(abs))
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", false
	}
	slash := filepath.ToSlash(rel)
	if !model.ValidFailurePath(slash) {
		return "", false
	}
	return slash, true
}

func pathBase(p string) string {
	if i := strings.LastIndex(p, "/"); i >= 0 {
		return p[i+1:]
	}
	return p
}

func parseLocatorOutput(out string) ([]rawFail, []string, bool) {
	lines := strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n")
	if named, pkgs, sawNamed, ok := parseLocatorJSON(lines); ok {
		return named, pkgs, sawNamed
	}
	return parseLocatorText(lines)
}

func parseLocatorJSON(lines []string) ([]rawFail, []string, bool, bool) {
	recognized := false
	sawNamed := false
	var named []rawFail
	var pkgs []string
	cites := map[string]cite{}
	seen := map[string]bool{}
	order := 0
	for _, line := range lines {
		if !strings.HasPrefix(line, "{") || len(line) > failureLocateScanLimit {
			continue
		}
		var event struct {
			Action     string
			Package    string
			ImportPath string
			Test       string
			Output     string
		}
		if json.Unmarshal([]byte(line), &event) != nil {
			continue
		}
		switch event.Action {
		case "pass", "fail", "skip", "output", "build-fail":
			recognized = true
		default:
			continue
		}
		pkg := event.Package
		if pkg == "" {
			pkg = event.ImportPath
		}
		namedAttempt := event.Action == "fail" && strings.TrimSpace(event.Test) != ""
		if pkg != "" && !validImportPath(pkg) {
			if namedAttempt {
				sawNamed = true
			}
			continue
		}
		switch event.Action {
		case "build-fail":
			if pkg != "" {
				pkgs = append(pkgs, pkg)
			}
		case "fail":
			if strings.TrimSpace(event.Test) == "" {
				if pkg != "" {
					pkgs = append(pkgs, pkg)
				}
				continue
			}
			sawNamed = true
			parent, ok := parentTest(event.Test)
			if !ok {
				continue
			}
			key := pkg + "\n" + parent
			if seen[key] || len(named) >= failureLocateMaxRaw {
				continue
			}
			seen[key] = true
			order++
			named = append(named, rawFail{importPath: pkg, test: parent, order: order})
		case "output":
			parent, ok := parentTest(event.Test)
			if !ok {
				continue
			}
			key := pkg + "\n" + parent
			if c, ok := cites[key]; ok && c.seen {
				continue
			}
			if c, seenCite := firstCite(event.Output); seenCite {
				cites[key] = c
			}
		}
	}
	if !recognized {
		return nil, nil, false, false
	}
	for i := range named {
		key := named[i].importPath + "\n" + named[i].test
		if c, ok := cites[key]; ok {
			named[i].cite = c
		}
	}
	return named, pkgs, sawNamed, true
}

func parseLocatorText(lines []string) ([]rawFail, []string, bool) {
	var named []rawFail
	var pkgs []string
	var current *rawFail
	sawNamed := false
	order := 0
	flush := func() {
		if current == nil {
			return
		}
		if current.test != "" && len(named) < failureLocateMaxRaw {
			named = append(named, *current)
		}
		current = nil
	}
	for _, line := range lines {
		line = stripTestFraming(strings.TrimRight(line, "\r"))
		if strings.HasPrefix(strings.TrimSpace(line), "--- FAIL:") {
			sawNamed = true
		}
		if parent, ok := failParent(line); ok {
			if current != nil && current.test == parent {
				continue
			}
			flush()
			if len(named) >= failureLocateMaxRaw {
				current = nil
				continue
			}
			order++
			current = &rawFail{test: parent, order: order}
			continue
		}
		if pkg, ok := failPackage(line); ok {
			if current != nil && current.importPath == "" {
				current.importPath = pkg
			}
			for i := range named {
				if named[i].importPath == "" {
					named[i].importPath = pkg
				}
			}
			pkgs = append(pkgs, pkg)
			flush()
			continue
		}
		if current != nil && !current.cite.seen {
			if c, seen := parseCite(line); seen {
				current.cite = c
			}
		}
	}
	flush()
	return named, pkgs, sawNamed
}

func failParent(line string) (string, bool) {
	if hasUnsafeControl(line) {
		return "", false
	}
	trim := strings.TrimSpace(line)
	const prefix = "--- FAIL: "
	if !strings.HasPrefix(trim, prefix) {
		return "", false
	}
	name := strings.TrimPrefix(trim, prefix)
	if i := strings.Index(name, " ("); i > 0 {
		name = name[:i]
	}
	return parentTest(name)
}

func failPackage(line string) (string, bool) {
	if len(line) > 512 || hasUnsafeControl(line) || !strings.HasPrefix(line, "FAIL\t") {
		return "", false
	}
	rest := strings.TrimPrefix(line, "FAIL\t")
	pkg, _, _ := strings.Cut(rest, "\t")
	pkg = strings.TrimSpace(pkg)
	if i := strings.Index(pkg, " ["); i >= 0 {
		pkg = strings.TrimSpace(pkg[:i])
	}
	if !validImportPath(pkg) {
		return "", false
	}
	return pkg, true
}

func parentTest(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if i := strings.IndexByte(name, '/'); i >= 0 {
		name = name[:i]
	}
	if !model.ValidFailureTest(name) {
		return "", false
	}
	return name, true
}

func firstCite(out string) (cite, bool) {
	if len(out) > 8192 {
		out = out[:8192]
	}
	for _, line := range strings.Split(out, "\n") {
		if c, seen := parseCite(line); seen {
			return c, true
		}
	}
	return cite{}, false
}

func parseCite(line string) (cite, bool) {
	line = stripTestFraming(strings.TrimRight(line, "\r"))
	if line == "" || strings.IndexFunc(line, unicode.IsControl) >= 0 {
		return cite{}, false
	}
	if len(line) > 512 {
		line = line[:512]
	}
	match := failureLocationRE.FindStringSubmatch(line)
	if match == nil {
		return cite{}, false
	}
	n, err := strconv.Atoi(match[2])
	if err != nil || n <= 0 || n > 1_000_000 || !citeTokenOK(match[1]) {
		return cite{seen: true}, true
	}
	return cite{path: match[1], line: n, seen: true, ok: true}, true
}

func stripTestFraming(s string) string {
	if !strings.ContainsAny(s, "\x0e\x0f") {
		return s
	}
	return strings.Map(func(r rune) rune {
		if r == 0x0e || r == 0x0f {
			return -1
		}
		return r
	}, s)
}

func hasUnsafeControl(s string) bool {
	for _, r := range s {
		if r == '\t' {
			continue
		}
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

var driveAbsoluteRE = regexp.MustCompile(`^[A-Za-z]:[\\/]`)

func citeTokenOK(p string) bool {
	// Permit drive syntax only for absolute paths. absInside still checks
	// the original path against the worktree before accepting a line.
	if len(p) > 300 {
		return false
	}
	if driveAbsoluteRE.MatchString(p) {
		p = strings.ReplaceAll(p, `\`, "/")
		p = p[2:]
	}
	if p == "" || hasDotDot(p) || strings.Contains(p, `\`) || strings.Contains(p, ":") {
		return false
	}
	for _, r := range p {
		if unicode.IsControl(r) || strings.ContainsRune(" $`\"';|&<>", r) {
			return false
		}
	}
	return true
}

func hasDotDot(s string) bool {
	for _, seg := range strings.Split(strings.ReplaceAll(s, `\`, "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func validImportPath(s string) bool {
	if s == "" || len(s) > 200 || hasDotDot(s) || strings.HasPrefix(s, "/") || strings.HasSuffix(s, "/") || strings.Contains(s, "//") {
		return false
	}
	for _, r := range s {
		if r == '/' || r == '.' || r == '+' || r == '~' || r == '-' {
			continue
		}
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' {
			return false
		}
	}
	return true
}

func dedupeNamed(in []rawFail) []rawFail {
	seen := map[string]int{}
	var out []rawFail
	for _, fail := range in {
		key := fail.importPath + "\n" + fail.test
		if i, ok := seen[key]; ok {
			if !out[i].cite.ok && fail.cite.ok {
				order := out[i].order
				out[i] = fail
				out[i].order = order
			}
			continue
		}
		seen[key] = len(out)
		out = append(out, fail)
	}
	return out
}

func goTestPatterns(command string) []string {
	fields := strings.Fields(command)
	if len(fields) < 2 || fields[0] != "go" || fields[1] != "test" {
		return nil
	}
	var pkgs []string
	for i := 2; i < len(fields); i++ {
		field := fields[i]
		if field == "-args" || field == "--" {
			break
		}
		if strings.HasPrefix(field, "-") {
			name, _, hasEq := strings.Cut(field, "=")
			if !hasEq && goTestFlagTakesArg(name) && i+1 < len(fields) {
				i++
			}
			continue
		}
		if isPackageArg(field) {
			pkgs = append(pkgs, field)
		}
	}
	if len(pkgs) == 0 {
		return []string{"."}
	}
	return pkgs
}

func goTestFlagTakesArg(name string) bool {
	switch name {
	case "-bench", "-benchtime", "-count", "-cpu", "-list", "-parallel", "-run",
		"-shuffle", "-timeout", "-vet", "-blockprofile", "-coverprofile",
		"-cpuprofile", "-memprofile", "-mutexprofile", "-outputdir", "-trace",
		"-exec", "-o", "-p", "-coverpkg", "-modfile", "-overlay":
		return true
	default:
		return false
	}
}

func isPackageArg(s string) bool {
	if s == "." || s == "all" {
		return true
	}
	if strings.HasPrefix(s, "-") || unsafePattern(s) {
		return false
	}
	return strings.HasPrefix(s, "./") || strings.Contains(s, "/") || strings.HasSuffix(s, "...")
}
