package main

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Per-project automation, driven by the checkboxes in the git view: merge PRs once CI is green, tag the
// default branch after a PR was merged, and helm upgrade when a new release appears. A background loop
// does the work, so it keeps running with no browser open.

// helmTarget is the helm command to run. Command is free text (so it can carry -f .uploaded/values.yaml
// and the like); <tag> in it is replaced with the release tag minus its "v". Release, Namespace and
// Chart are only read to migrate settings saved before Command existed.
type helmTarget struct {
	Command   string `json:"command"`
	Release   string `json:"release,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Chart     string `json:"chart,omitempty"`
}

type automation struct {
	AutoMerge bool       `json:"autoMerge"`
	AutoTag   bool       `json:"autoTag"`
	AutoHelm  bool       `json:"autoHelm"`
	Helm      helmTarget `json:"helm"`
}

// autoState is what the loop remembers between ticks.
type autoState struct {
	LastMerged string `json:"lastMerged"` // merged_at of the newest PR already handled by auto-tag
	Deployed   string `json:"deployed"`   // release tag last upgraded successfully
	Attempted  string `json:"attempted"`  // release tag auto-helm last tried, so a failure is not retried every minute
	Event      string `json:"event"`      // last thing the automation did, for the UI
	EventOK    bool   `json:"eventOk"`
	EventAt    int64  `json:"eventAt"`
}

func autoKey(id int64) string  { return "automation:" + strconv.FormatInt(id, 10) }
func stateKey(id int64) string { return "automation_state:" + strconv.FormatInt(id, 10) }

func loadAutomation(id int64) (a automation) {
	json.Unmarshal([]byte(getSetting(autoKey(id))), &a)
	return
}

var (
	stateMu   sync.Mutex
	upgrading = map[int64]bool{}
)

func loadState(id int64) (s autoState) {
	json.Unmarshal([]byte(getSetting(stateKey(id))), &s)
	return
}

func saveState(id int64, s autoState) {
	b, _ := json.Marshal(s)
	setSetting(stateKey(id), string(b))
}

// record stores the last event shown in the UI.
func record(id int64, ok bool, text string) {
	stateMu.Lock()
	defer stateMu.Unlock()
	s := loadState(id)
	s.Event, s.EventOK, s.EventAt = text, ok, time.Now().Unix()
	saveState(id, s)
}

func defaultChart(p project) string {
	return "oci://ghcr.io/" + strings.ToLower(p.Owner) + "/charts/" + p.Repo
}

// defaultName is the repo name as a Kubernetes name, used to prefill the helm release and namespace.
func defaultName(p project) string { return strings.ToLower(p.Repo) }

// command is what is shown and run: the saved command, else one built from the old fields or the defaults.
func (h helmTarget) command(p project) string {
	if h.Command != "" {
		return h.Command
	}
	rel, ns, chart := h.Release, h.Namespace, h.Chart
	if rel == "" {
		rel = defaultName(p)
	}
	if ns == "" {
		ns = defaultName(p)
	}
	if chart == "" {
		chart = defaultChart(p)
	}
	return "helm upgrade " + rel + " " + chart + " --version <tag> --namespace " + ns + " --reuse-values --wait --timeout 10m"
}

// splitArgs splits on whitespace with '…' and "…" quoting. No shell is involved, so nothing is expanded.
func splitArgs(s string) ([]string, error) {
	var args []string
	var cur strings.Builder
	var quote rune
	inArg := false
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			} else {
				cur.WriteRune(r)
			}
		case r == '\'' || r == '"':
			quote, inArg = r, true
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if inArg {
				args = append(args, cur.String())
				cur.Reset()
				inArg = false
			}
		default:
			cur.WriteRune(r)
			inArg = true
		}
	}
	if quote != 0 {
		return nil, errors.New("unterminated quote")
	}
	if inArg {
		args = append(args, cur.String())
	}
	return args, nil
}

// helmArgs parses a command into the arguments after "helm", with <tag> filled in.
func helmArgs(command, tag string) ([]string, error) {
	args, err := splitArgs(strings.ReplaceAll(command, "<tag>", strings.TrimPrefix(tag, "v")))
	if err != nil {
		return nil, err
	}
	if len(args) < 4 || args[0] != "helm" || args[1] != "upgrade" {
		return nil, errors.New("the command must start with: helm upgrade <release> <chart>")
	}
	return args[1:], nil
}

func (a automation) validate() error {
	if !a.AutoHelm && a.Helm == (helmTarget{}) {
		return nil
	}
	if _, err := helmArgs(a.Helm.Command, "v0.0.0"); err != nil {
		return &httpErr{400, "Invalid helm command: " + err.Error()}
	}
	return nil
}

// GET /api/projects/{id}/automation
func handleGetAutomation(w http.ResponseWriter, r *http.Request) {
	p, ok := githubProject(w, r)
	if !ok {
		return
	}
	a := loadAutomation(p.ID)
	// Only prefilled for display: nothing is stored until the user saves, so autoHelm stays idle.
	a.Helm = helmTarget{Command: a.Helm.command(p)}
	stateMu.Lock()
	s := loadState(p.ID)
	busy := upgrading[p.ID]
	stateMu.Unlock()
	writeJSON(w, map[string]any{"automation": a, "event": s.Event, "eventOk": s.EventOK, "eventAt": s.EventAt,
		"deployed": s.Deployed, "upgrading": busy, "kubeconfigSet": kubeconfigSet()})
}

// PUT /api/projects/{id}/automation
func handleSetAutomation(w http.ResponseWriter, r *http.Request) {
	p, ok := githubProject(w, r)
	if !ok {
		return
	}
	var a automation
	if !readJSON(w, r, &a) {
		return
	}
	a.Helm = helmTarget{Command: strings.TrimSpace(a.Helm.Command)}
	if a.AutoHelm {
		if err := a.validate(); err != nil {
			fail(w, err)
			return
		}
		if !kubeconfigSet() {
			writeErr(w, 400, "Upload a kubeconfig in Settings first")
			return
		}
	}
	// Start from "now" when a step is switched on, so enabling it never acts on old PRs or releases.
	prev := loadAutomation(p.ID)
	stateMu.Lock()
	s := loadState(p.ID)
	if a.AutoTag && (!prev.AutoTag || s.LastMerged == "") {
		s.LastMerged = time.Now().UTC().Format(time.RFC3339)
	}
	if a.AutoHelm && !prev.AutoHelm {
		var rel struct {
			TagName string `json:"tag_name"`
		}
		if err := gh(repoBase(p)+"/releases/latest", &rel); err == nil {
			s.Deployed = rel.TagName
		}
	}
	saveState(p.ID, s)
	stateMu.Unlock()
	b, _ := json.Marshal(a)
	setSetting(autoKey(p.ID), string(b))
	writeJSON(w, map[string]bool{"ok": true})
}

// POST /api/projects/{id}/helm-upgrade runs the upgrade now with the latest release. It answers at once
// (the request timeout is shorter than a helm --wait); the outcome shows up as the automation's last event.
func handleHelmUpgrade(w http.ResponseWriter, r *http.Request) {
	p, ok := githubProject(w, r)
	if !ok {
		return
	}
	a := loadAutomation(p.ID)
	a.Helm = helmTarget{Command: a.Helm.command(p)}
	if err := a.validate(); err != nil {
		fail(w, err)
		return
	}
	if !kubeconfigSet() {
		writeErr(w, 400, "Upload a kubeconfig in Settings first")
		return
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := gh(repoBase(p)+"/releases/latest", &rel); err != nil {
		fail(w, err)
		return
	}
	if !startUpgrade(p, a.Helm, rel.TagName) {
		writeErr(w, 409, "An upgrade is already running")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	json.NewEncoder(w).Encode(map[string]string{"tag": rel.TagName})
}

func repoBase(p project) string { return "/repos/" + p.Owner + "/" + p.Repo }

// startUpgrade runs helm in the background; false if one is already running for the project.
func startUpgrade(p project, h helmTarget, tag string) bool {
	stateMu.Lock()
	if upgrading[p.ID] {
		stateMu.Unlock()
		return false
	}
	upgrading[p.ID] = true
	stateMu.Unlock()
	go func() {
		out, err := helmUpgrade(p, h, tag)
		stateMu.Lock()
		delete(upgrading, p.ID)
		s := loadState(p.ID)
		s.EventAt, s.Attempted = time.Now().Unix(), tag
		if err != nil {
			s.Event, s.EventOK = "helm upgrade to "+tag+" failed: "+out, false
		} else {
			s.Event, s.EventOK, s.Deployed = "helm upgrade to "+tag+" done", true, tag
		}
		saveState(p.ID, s)
		stateMu.Unlock()
		if err != nil {
			log.Printf("automation: project %d: helm upgrade %s: %v", p.ID, tag, err)
		}
	}()
	return true
}

func helmUpgrade(p project, h helmTarget, tag string) (string, error) {
	bin, err := exec.LookPath("helm")
	if err != nil {
		return "helm is not installed", err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	args, err := helmArgs(h.Command, tag)
	if err != nil {
		return err.Error(), err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = p.Dir // so relative paths such as .uploaded/values.yaml resolve
	cmd.Env = append(os.Environ(), kubeEnv()...)
	b, err := cmd.CombinedOutput()
	msg := strings.TrimSpace(string(b))
	if len(msg) > 400 {
		msg = msg[len(msg)-400:]
	}
	if err != nil && msg == "" {
		msg = err.Error()
	}
	return msg, err
}

// ---- the loop ----

func startAutomation() {
	go func() {
		for range time.Tick(time.Minute) {
			runAutomation()
		}
	}()
}

func runAutomation() {
	if githubToken() == "" {
		return
	}
	rows, err := db.Query(`SELECT ` + projCols + ` FROM projects WHERE owner IS NOT NULL AND owner != ''`)
	if err != nil {
		return
	}
	var ps []project
	for rows.Next() {
		if p, err := scanProject(rows); err == nil {
			ps = append(ps, p)
		}
	}
	rows.Close() // the pool has a single connection; release it before the per-project work
	for _, p := range ps {
		a := loadAutomation(p.ID)
		if !a.AutoMerge && !a.AutoTag && !a.AutoHelm {
			continue
		}
		if a.AutoMerge {
			autoMerge(p)
		}
		if a.AutoTag {
			autoTag(p)
		}
		if a.AutoHelm {
			autoHelm(p, a)
		}
	}
}

// noCIGrace is how long a push or release may go without any check run appearing before the repo is
// taken to have no CI for it. Runs register a few seconds after a push, so merging at once would race them.
const noCIGrace = time.Minute

// noChecksOK reports whether enough time has passed since `since` (push, release) to conclude that no
// CI will run. A zero time (unparsable timestamp) never qualifies.
func noChecksOK(since, now time.Time) bool {
	return !since.IsZero() && now.Sub(since) >= noCIGrace
}

// workflowPending reports whether a workflow run for ref (a branch SHA or a tag) is queued or running.
// A queued job has no check run until a runner picks it up, but its workflow run exists at once, so this
// tells "waiting for a runner" apart from "no CI". Errors (e.g. a token without Actions access) count
// as not pending and leave the decision to the grace period.
func workflowPending(base, ref string) bool {
	var c struct{ SHA string }
	if len(ref) != 40 && gh(base+"/commits/"+ref, &c) == nil {
		ref = c.SHA
	}
	var wr struct {
		Runs []struct{ Status string } `json:"workflow_runs"`
	}
	if gh(base+"/actions/runs?head_sha="+ref+"&per_page=100", &wr) != nil {
		return false
	}
	for _, r := range wr.Runs {
		if r.Status != "completed" {
			return true
		}
	}
	return false
}

// checksGreen reports whether all check runs on ref have finished successfully. With no check runs it
// waits for any queued workflow run, and otherwise is green only once noCIGrace has passed since `since`,
// so repos without CI (or whose workflows are path-filtered away) are not stuck.
// An error means the checks could not be read at all, e.g. a token without the Checks permission.
func checksGreen(base, ref string, since time.Time) (bool, error) {
	var runs struct {
		Total int `json:"total_count"`
		Runs  []struct {
			Status     string
			Conclusion string
		} `json:"check_runs"`
	}
	if err := gh(base+"/commits/"+ref+"/check-runs?per_page=100", &runs); err != nil {
		return false, err
	}
	if runs.Total > len(runs.Runs) {
		return false, nil
	}
	if len(runs.Runs) == 0 {
		return !workflowPending(base, ref) && noChecksOK(since, time.Now()), nil
	}
	for _, c := range runs.Runs {
		if c.Status != "completed" || (c.Conclusion != "success" && c.Conclusion != "neutral" && c.Conclusion != "skipped") {
			return false, nil
		}
	}
	return true, nil
}

// autoMerge merges open, non-draft PRs whose checks have all finished successfully and that GitHub
// reports as cleanly mergeable. A PR that still has no checks a minute after its last push (and no workflow is queued) is merged too.
func autoMerge(p project) {
	base := repoBase(p)
	var open []struct {
		Number int `json:"number"`
		Title  string
		Draft  bool
		Head   struct{ SHA string }
		// updated_at moves on every push (and on comments, which only delays a merge).
		UpdatedAt time.Time `json:"updated_at"`
	}
	if err := gh(base+"/pulls?state=open&per_page=30", &open); err != nil {
		return
	}
	for _, pr := range open {
		if pr.Draft {
			continue
		}
		var detail struct {
			MergeableState string `json:"mergeable_state"`
		}
		if gh(base+"/pulls/"+strconv.Itoa(pr.Number), &detail) != nil || detail.MergeableState != "clean" {
			continue
		}
		green, err := checksGreen(base, pr.Head.SHA, pr.UpdatedAt)
		if err != nil {
			// Without this the PR is skipped every minute and nothing shows why.
			record(p.ID, false, "auto-merge of #"+strconv.Itoa(pr.Number)+" skipped, could not read checks: "+err.Error())
			continue
		}
		if !green {
			continue
		}
		if err := ghSend("PUT", base+"/pulls/"+strconv.Itoa(pr.Number)+"/merge", map[string]any{"merge_method": "merge", "sha": pr.Head.SHA}, nil); err != nil {
			record(p.ID, false, "auto-merge of #"+strconv.Itoa(pr.Number)+" failed: "+err.Error())
			continue
		}
		record(p.ID, true, "merged #"+strconv.Itoa(pr.Number)+" "+pr.Title)
	}
}

// nextPatch is the newest plain version in tags with its patch number raised by one; v0.1.0 if there is none.
func nextPatch(tags []string) string {
	sort.SliceStable(tags, func(i, j int) bool { return versionLess(tags[j], tags[i]) })
	for _, t := range tags {
		m := versionRe.FindStringSubmatch(t)
		if m == nil || m[4] != "" {
			continue
		}
		z, _ := strconv.Atoi(m[3])
		v := ""
		if strings.HasPrefix(t, "v") {
			v = "v"
		}
		return v + m[1] + "." + m[2] + "." + strconv.Itoa(z+1)
	}
	return "v0.1.0"
}

// autoTag tags the head of the default branch with the next patch version when a PR was merged since the
// last tick. Several merges in one tick give one tag.
func autoTag(p project) {
	base := repoBase(p)
	var closed []struct {
		MergedAt string `json:"merged_at"`
	}
	if gh(base+"/pulls?state=closed&sort=updated&direction=desc&per_page=30", &closed) != nil {
		return
	}
	stateMu.Lock()
	last := loadState(p.ID).LastMerged
	stateMu.Unlock()
	lastT, _ := time.Parse(time.RFC3339, last)
	newest, newestT := last, lastT
	for _, c := range closed {
		if t, err := time.Parse(time.RFC3339, c.MergedAt); err == nil && t.After(newestT) {
			newest, newestT = c.MergedAt, t
		}
	}
	if !newestT.After(lastT) {
		return
	}
	var tags []struct{ Name string }
	if err := gh(base+"/tags?per_page=100", &tags); err != nil {
		return
	}
	names := make([]string, len(tags))
	for i, t := range tags {
		names[i] = t.Name
	}
	name := nextPatch(names)
	var head struct {
		SHA string `json:"sha"`
	}
	if err := gh(base+"/commits/HEAD", &head); err != nil {
		return
	}
	err := ghSend("POST", base+"/git/refs", map[string]any{"ref": "refs/tags/" + name, "sha": head.SHA}, nil)
	// Mark the merge as handled even if the tag failed, so a broken tag does not retry every minute.
	stateMu.Lock()
	s := loadState(p.ID)
	s.LastMerged = newest
	saveState(p.ID, s)
	stateMu.Unlock()
	if err != nil {
		record(p.ID, false, "auto-tag "+name+" failed: "+err.Error())
		return
	}
	record(p.ID, true, "created tag "+name)
}

// autoHelm upgrades when the latest release differs from the one last deployed and CI on its tag is green.
// The release is created by the last step of the release job, so that job is still running when it appears.
func autoHelm(p project, a automation) {
	if !kubeconfigSet() || a.Helm.Command == "" {
		return
	}
	var rel struct {
		TagName     string    `json:"tag_name"`
		PublishedAt time.Time `json:"published_at"`
	}
	if err := gh(repoBase(p)+"/releases/latest", &rel); err != nil {
		return // 404 just means there is no release yet
	}
	stateMu.Lock()
	st := loadState(p.ID)
	busy := upgrading[p.ID]
	stateMu.Unlock()
	if rel.TagName == "" || rel.TagName == st.Deployed || rel.TagName == st.Attempted || busy {
		return
	}
	if a.validate() != nil {
		return
	}
	if green, err := checksGreen(repoBase(p), rel.TagName, rel.PublishedAt); err != nil {
		record(p.ID, false, "helm upgrade of "+rel.TagName+" skipped, could not read checks: "+err.Error())
		return
	} else if !green {
		return // not marked attempted, so the next tick checks again
	}
	startUpgrade(p, a.Helm, rel.TagName)
}
