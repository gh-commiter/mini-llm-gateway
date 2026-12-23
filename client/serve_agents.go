package main

// Codex CLI in Grok CLI kot agenta (kot RouterCore/Codex.swift in Grok.swift): claude-codex, claude-codex-<model>,
// claude-grok, claude-grok-<model>. Privzeto izklopljena; agent dela le v sinhronizirani kopiji mape odjemalca.
// Peskovnik postavi CLI sam (Codex: workspace-write / read-only, na Linuxu Landlock in seccomp; Grok: workspace /
// read-only). Oba bereta povsod: Grok dobi pravila --deny za mapo nastavitev. Windows (#68): Grok v škatli MXC (mxc.go);
// Codex in Copilot se v njej ne zaženeta (outsideBox), zato le z allowUnsandboxedBash. Skrbniški API zavrne
// procese agentov (peer check).

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"minigw/coreapi"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// agentCLI: nastavitve Codex ali Grok (JSON v API kot na Macu: enabled, path, write, network, models).
type agentCLI struct {
	Enabled    bool     `json:"enabled,omitempty"`
	Executable string   `json:"executable,omitempty"` // prazno = iz PATH
	Models     []string `json:"models"`               // null = vsi modeli računa (tudi prihodnji); seznam = le ti
	ReadOnly   bool     `json:"readOnly,omitempty"`   // brez pisanja v mapo seje
	Network    bool     `json:"network,omitempty"`    // Codex: omrežje za ukaze v sandboxu; Copilot: spletna orodja (url)
	Write      bool     `json:"write,omitempty"`      // Copilot: pisanje (privzeto le branje)
	Commands   bool     `json:"commands,omitempty"`   // Copilot: ukazi lupine (izrecno dovoljenje)
	AskOthers  bool     `json:"askOthers,omitempty"`  // agent sme vprašati druge modele tega prehoda (serve_agentcalls.go)
	Work       string   `json:"work,omitempty"`       // #45: najvišji način za pisanje (sync, worktree); "" = direct, vsi načini
}

func (a agentCLI) modelEnabled(m string) bool { return a.Models == nil || slices.Contains(a.Models, m) }

// canWrite: Codex in Grok pišeta, razen z ReadOnly; Copilot le z Write (privzeto le branje, kot na Macu).
func (a agentCLI) canWrite(k agentKind) bool {
	if k.name == "copilot" {
		return a.Write
	}
	return !a.ReadOnly
}

// allowsModel: Codex, Grok: model računa (nil = vsi); Copilot: le našteta imena (Copilot nima seznama modelov).
func (a agentCLI) allowsModel(k agentKind, m string) bool {
	if k.name == "copilot" {
		return slices.Contains(a.Models, m)
	}
	return a.modelEnabled(m)
}

type agentKind struct {
	name, prefix, bin string
	conf              func(serveConfig) agentCLI
}

var (
	codexKind   = agentKind{"codex", "claude-codex", "codex", func(c serveConfig) agentCLI { return c.Codex }}
	grokKind    = agentKind{"grok", "claude-grok", "grok", func(c serveConfig) agentCLI { return c.Grok }}
	copilotKind = agentKind{"copilot", "claude-copilot", "copilot", func(c serveConfig) agentCLI { return c.Copilot }}
)

// match: »claude-codex« = privzeti model ("", true), »claude-codex-<m>« = m; ok=false, če ime ni tega agenta.
func (k agentKind) match(model string) (string, bool) {
	if model == k.prefix {
		return "", true
	}
	if m, ok := strings.CutPrefix(model, k.prefix+"-"); ok && m != "" {
		return m, true
	}
	return "", false
}

// validAgentModel: ime za -m: le [A-Za-z0-9._:/-], ne na začetku »-« (sicer zastavica CLI), kot Router.validModel.
var validAgentModel = regexp.MustCompile(`^[A-Za-z0-9._:/][A-Za-z0-9._:/-]{0,127}$`)

// resolveAgent: nastavljena pot ali iz PATH; na Windows le .exe (paketni ovoj npm bi tekel prek cmd.exe), ali
// izvorni program v paketu npm ob ovoju (npmNative: codex.exe, copilot.exe).
func resolveAgent(k agentKind, configured string) (string, error) {
	p := configured
	if p == "" {
		if runtime.GOOS == "windows" {
			p = lookPath(k.bin + ".exe")
		}
		if p == "" {
			if p = lookPath(k.bin); p == "" {
				return "", nil
			}
		}
	} else if st, err := os.Stat(p); err != nil || st.IsDir() {
		return "", fmt.Errorf("%s not found at %s", k.bin, p)
	}
	if runtime.GOOS != "windows" || strings.EqualFold(filepath.Ext(p), ".exe") {
		return p, nil
	}
	if exe := npmNative(k.name, filepath.Dir(p), runtime.GOARCH); exe != "" {
		return exe, nil
	}
	hint := map[string]string{"codex": " (npm install -g @openai/codex)", "copilot": " (npm install -g @github/copilot installs its copilot.exe; reinstall if it is missing)"}[k.name]
	return "", fmt.Errorf("%s is not an .exe and minigw serve does not run batch files: install the native %s.exe%s or set its path", p, k.bin, hint)
}

// npmNative (#77): izvorni program v paketu npm ob ovoju (copilot.cmd/.ps1 v dir). Copilot: npm-loader.js prek node
// le zažene copilot.exe iz platformnega paketa (@github/copilot-win32-<arch>, pri -g vgnezden v paketu), zato teče
// ta neposredno, brez node in ovoja. ponytail: v 0.5.24 se na Windows ne zažene (copilotUnsupported); ostane za #81,
// ko Copilot spet podpremo (zazna in prikaže najdeni copilot.exe).
func npmNative(name, dir, goarch string) string {
	pats := map[string][]string{"codex": {"@openai/codex/vendor/*/codex/codex.exe"}}[name]
	if name == "copilot" { // najprej arhitektura minigw, nato druga (x64 minigw na ARM64 Windows, Copilot arm64)
		archs := []string{"x64", "arm64"}
		if goarch == "arm64" {
			slices.Reverse(archs)
		}
		for _, a := range archs {
			pats = append(pats, "@github/copilot/node_modules/@github/copilot-win32-"+a+"/copilot.exe", "@github/copilot-win32-"+a+"/copilot.exe")
		}
	}
	for _, pat := range pats {
		m, _ := filepath.Glob(filepath.Join(dir, "node_modules", filepath.FromSlash(pat)))
		for _, f := range m {
			if st, err := os.Lstat(f); err == nil && st.Mode().IsRegular() {
				return f
			}
		}
	}
	return ""
}

// agentModel: model računa za seznam in tabelo v nastavitvah.
type agentModel struct {
	Slug        string `json:"slug"`
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Window      int    `json:"window,omitempty"`
	Enabled     bool   `json:"enabled"`
}

var agentCatalogs sync.Map // ime|pot → katalog (5 min)

type cachedCatalog struct {
	models []agentModel
	at     time.Time
}

// agentCatalog: Codex »codex debug models« (JSON), Grok »grok models« (besedilo); največ 20 s, 5 min v predpomnilniku.
// dir (#68): delovna mapa poizvedbe (Scratch\tmp), ne sistemska začasna mapa.
func agentCatalog(k agentKind, exe, dir string) []agentModel {
	key := k.name + "|" + exe
	if v, ok := agentCatalogs.Load(key); ok && time.Since(v.(cachedCatalog).at) < 5*time.Minute {
		return v.(cachedCatalog).models
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	args := []string{"models"}
	if k.name == "codex" {
		args = []string{"debug", "models"}
	}
	if k.name == "codex" { // #59: brez projektnih nastavitev (.codex/config.toml) v začasni mapi ali nad njo
		args = append(codexUntrusted(dir), args...)
	}
	cmd := commandContext(ctx, exe, args...)
	cmd.Dir = dir
	out, _ := cmd.Output()
	models := parseCodexCatalog(out)
	if k.name == "grok" {
		models = parseGrokCatalog(string(out))
	}
	if len(models) > 0 {
		agentCatalogs.Store(key, cachedCatalog{models, time.Now()})
	}
	return models
}

func parseCodexCatalog(data []byte) []agentModel {
	var list []map[string]any
	if json.Unmarshal(data, &list) != nil {
		var obj struct {
			Models []map[string]any `json:"models"`
		}
		json.Unmarshal(data, &obj)
		list = obj.Models
	}
	var out []agentModel
	for _, m := range list {
		slug, _ := m["slug"].(string)
		if slug == "" || m["visibility"] == "hide" {
			continue
		}
		name, _ := m["display_name"].(string)
		if name == "" {
			name = slug
		}
		desc, _ := m["description"].(string)
		win, _ := m["context_window"].(float64)
		out = append(out, agentModel{Slug: slug, Name: name, Description: desc, Window: int(win)})
	}
	return out
}

// parseGrokCatalog: vrstice za »Available models:« (»  * grok-4.7 (default)«).
func parseGrokCatalog(text string) []agentModel {
	_, rest, ok := strings.Cut(text, "Available models:")
	if !ok {
		return nil
	}
	var out []agentModel
	for _, line := range strings.Split(rest, "\n") {
		if f := strings.Fields(strings.Trim(strings.TrimSpace(line), "*- ")); len(f) > 0 {
			out = append(out, agentModel{Slug: f[0], Name: f[0]})
		}
	}
	return out
}

// codexArgs: kot Codex.args na Macu. Agent piše le v mapi seje in dovoljenih mapah (sandbox Codex); brez orodij
// (naslovi, povzetki) le branje in brez zapisa seje. resume: nit Codex za nadaljevanje (možnosti exec veljajo zanjo).
func codexArgs(cwd string, extraDirs []string, agent bool, output, model string, write, network bool, resume string, gits []string, path string, deny []string) []string {
	a := []string{"exec", "--json", "--skip-git-repo-check", "--color", "never", "-C", cwd, "-o", output}
	if model != "" {
		a = append(a, "-m", model)
	}
	// Sandbox tudi kot -c: »exec resume« nima --sandbox in --add-dir, -c pa sprejme (I5).
	sandbox := []string{"-c", `sandbox_mode="read-only"`}
	if agent && write && len(gits) > 0 { // #40: klon, profil dovoljenj namesto workspace-write
		sandbox = codexTreeProfile(append([]string{cwd}, extraDirs...), gits, deny, network, path)
	} else if agent && write {
		a = append(a, "--sandbox", "workspace-write")
		for _, d := range extraDirs {
			a = append(a, "--add-dir", d)
		}
		roots, _ := json.Marshal(append([]string{}, extraDirs...)) // niz JSON je veljaven niz TOML
		sandbox = []string{"-c", `sandbox_mode="workspace-write"`, "-c", fmt.Sprintf("sandbox_workspace_write.network_access=%v", network),
			"-c", "sandbox_workspace_write.writable_roots=" + string(roots)}
	} else {
		a = append(a, "--sandbox", "read-only")
	}
	if !agent {
		a = append(a, "--ephemeral")
	}
	a = append(a, codexUntrusted(cwd)...)
	a = append(a, "--ignore-rules", "-c", `approval_policy="never"`) // codex 0.180: untrusted project => unless-trusted, exec rejects every command; the sandbox decides
	if resume != "" {
		a = append(a, "resume", resume)
	}
	return append(append(a, sandbox...), "-") // navodila prek stdin
}

// codexUntrusted (#59, kot Codex.untrustedProjects na Macu): projektne nastavitve (.codex/config.toml v mapi seje ali
// nad njo: notify, mcp_servers, hooki) Codex naloži le za zaupanja vredne mape v ~/.codex/config.toml in bi tekle zunaj
// peskovnika. Vsaka nadmapa cwd (tudi pot brez simbolnih povezav, ključ Codex) je za ta zagon »untrusted«: -c se združi
// nad uporabnikovo tabelo projects in natančen ključ mape prevlada. Windows: Codex ključe primerja z malimi črkami.
func codexUntrusted(cwd string) []string {
	keys := map[string]bool{}
	starts := []string{filepath.Clean(cwd)}
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		starts = append(starts, r)
	}
	if f := codexFinalPath(cwd); f != "" { // Windows: stičišča (codexpath_windows.go)
		starts = append(starts, f)
	}
	for _, d := range starts {
		for {
			if runtime.GOOS == "windows" {
				keys[strings.ToLower(d)] = true
			} else {
				keys[d] = true
			}
			up := filepath.Dir(d)
			if up == d {
				break
			}
			d = up
		}
	}
	var b strings.Builder
	for i, k := range slices.Sorted(maps.Keys(keys)) {
		q, _ := json.Marshal(k) // niz JSON je veljaven niz TOML
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(string(q) + `={trust_level="untrusted"}`)
	}
	return []string{"-c", "projects={" + b.String() + "}"}
}

// trimFinalPrefix: pot GetFinalPathNameByHandle brez »\\?\« (»\\?\UNC\« → »\\«), kot ključ Codex.
func trimFinalPrefix(s string) string {
	if r, ok := strings.CutPrefix(s, `\\?\UNC\`); ok {
		return `\\` + r
	}
	return strings.TrimPrefix(s, `\\?\`)
}

// agentHarnessGitEnv (#187): the git variables of the Codex and Grok harness in direct and sync mode (outside the worktree; the Claude CLI harness's too,
// claudeHarnessGitEnv). The harness runs git itself outside its sandbox in the client's folder: it has NO repository, as Copilot's (#81). The commands get it
// back where the harness can tell them apart: Codex through codexHarnessExclude, Claude CLI through CLAUDE_ENV_FILE; Grok cannot, its commands are told to
// run `env -u GIT_DIR git` (grokGitNote). Windows: Grok and Claude CLI run in the MXC box (or with no sandbox at all), so only Codex gets it there.
func agentHarnessGitEnv(dir string) []string {
	return []string{"GIT_DIR=" + os.DevNull, "GIT_CEILING_DIRECTORIES=" + filepath.Dir(dir)}
}

// codexHarnessExclude (#187): the agent's commands do not inherit the harness's agentHarnessGitEnv (as Codex.treeProfile on the Mac).
var codexHarnessExclude = []string{"-c", `shell_environment_policy.exclude=["GIT_DIR","GIT_CEILING_DIRECTORIES"]`}

// grokGitNote (#187): Grok's commands inherit the harness's agentHarnessGitEnv.
const grokGitNote = "In this run the folder's git repository is hidden from Grok's own process: run git in shell commands as `env -u GIT_DIR git …` (for example `env -u GIT_DIR git status`)."

// codexTreeProfile (#40, kot Codex.treeProfile na Macu): v klonu profil dovoljenj Codex namesto workspace-write, ki
// .git vsake pisljive mape zaklene v celoti (commit ni mogoč): .git vsakega klona pisljiv razen nastavitev, hookov,
// info, commondir in preusmeritev (git harnessa jih bere zunaj peskovnika). Ukazi agenta: PATH z ovojem in brez
// GIT_DIR, GIT_WORK_TREE, GIT_COMMON_DIR (harness: /dev/null), iskanje repozitorija ne nad klonom (L1). deny: mape
// brez dostopa (L3: mapa nastavitev prehoda, kot --deny pri Grok).
func codexTreeProfile(writable, gits, deny []string, network bool, path string) []string {
	fs := map[string]string{"/": "read"} // #67: nič v /tmp (vse pod Scratch; TMPDIR ukazov je .build/tmp klona)
	for _, d := range deny {
		fs[d] = "none"
	}
	for _, d := range writable {
		fs[d] = "write"
	}
	for _, g := range gits {
		fs[g] = "write"
		for _, d := range gitDenies {
			fs[filepath.Join(g, d)] = "read"
		}
		fs[filepath.Join(g, "modules")] = "read"  // V7: all of modules read-only (a submodule added during the run too) ...
		for _, sub := range submoduleGitDirs(g) { // ... each existing submodule git directory writable (a commit inside it), with the same denies
			fs[sub] = "write"
			for _, d := range submoduleDenies {
				fs[filepath.Join(sub, d)] = "read"
			}
		}

	}
	keys := slices.Sorted(maps.Keys(fs))
	var b strings.Builder
	for i, k := range keys {
		q, _ := json.Marshal(k)
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(string(q) + `="` + fs[k] + `"`)
	}
	p, _ := json.Marshal(path)
	c, _ := json.Marshal(filepath.Dir(filepath.Dir(gits[0]))) // nad vrhnjim klonom
	return []string{"-c", `default_permissions="minigw"`, "-c", "permissions.minigw.filesystem={" + b.String() + "}",
		"-c", fmt.Sprintf("permissions.minigw.network.enabled=%v", network),
		"-c", `shell_environment_policy.exclude=["GIT_DIR","GIT_WORK_TREE","GIT_COMMON_DIR"]`, "-c", "shell_environment_policy.set.PATH=" + string(p),
		"-c", "shell_environment_policy.set.GIT_CEILING_DIRECTORIES=" + string(c),
		"-c", `shell_environment_policy.set.MINIGW_SANDBOXED="1"`} // #67: le ukazi (v peskovniku), ne harness
}

// #121 (kot Grok.noShellNote, needsApproval): brez --always-approve (le branje, worktree, brez pisanja) tek brez uporabnika ukaza ne more odobriti;
// Grok sicer poseže po find in ls tudi za branje in obstane (»permission required«).
const grokNoShellNote = "In this run shell commands cannot be approved, so run_terminal_command does not work: do not call it. Look at files with list_dir, read_file and grep."

// The approval refusal has one evidence contract on both gateways (Swift: Grok.run): exit status 0, not cancelled by the client, no error event, empty answer,
// an end event with stopReason cancelled (a session id is not required) and the refusal text in the last 4000 bytes of stderr (tailBuffer).
const grokApprovalMarker = "headless run cannot ask for approval"
const grokNeedsApproval = "grok needed approval to run a command, which a headless run cannot give: a read-only run runs no commands. Ask for file tools only, or run without --minigw-ro (and allow Grok to change the folder in Mini Gateway → Settings)."

// grokArgs: kot Grok.args na Macu; jedrni sandbox »workspace« piše le v mapo seje (dodatnih map ne dovoli).
// Mapa nastavitev (žeton, ključ routerja, admin.secret, ključi prehodov) je prepovedana z --deny; Grok jih uporabi tudi
// za poti v ukazih lupine. Pravilo ima absolutno pot z enim »/« (preverjeno z grok 1.0.77; »//« ne velja).
func grokArgs(cwd, promptFile, cfgDir string, agent bool, model string, write bool, resume string) []string {
	a := []string{"--cwd", cwd, "--output-format", "streaming-json", "--prompt-file", promptFile}
	if model != "" {
		a = append(a, "-m", model)
	}
	for _, d := range scratchPaths(cfgDir) { // #83: dobesedno in kanonično
		cfg := filepath.ToSlash(d) + "/**"
		a = append(a, "--deny", "Read("+cfg+")", "--deny", "Edit("+cfg+")", "--deny", "Write("+cfg+")")
	}
	if agent && write {
		a = append(a, "--sandbox", "workspace", "--always-approve")
	} else {
		a = append(a, "--sandbox", "read-only", "--disable-web-search")
	}
	if resume != "" {
		a = append(a, "-r", resume)
	}
	return a
}

// copilotArgs: kot Copilot.args na Macu. Nikoli --allow-all-tools/-paths/-urls, --allow-all ali --yolo: v načinu -p Copilot
// zavrne vsako orodje brez --allow-tool; zavrnitve so tu še izrecno. Privzeto le branje; write le z dovoljenjem; lupine
// nikoli (#81 H1; gh in security še posebej, obramba v globino); url le z omrežjem. Brez sistemske začasne mape, vgrajenih MCP
// (GitHub s prijavo uporabnika), vprašanj in samodejnih posodobitev; seja po --session-id.
// Navodilo gre na stdin (brez -p; preverjeno s copilot 1.0.107), ne v ukazno vrstico: to vidijo ps in /proc/<pid>/cmdline.
// Brez --add-dir (M3): ta naloži .github/skills in .github/agents mape kot zaupanja vredne; agent vidi le mapo seje.
func copilotArgs(agent bool, model string, write, network bool, session string) []string {
	a := []string{"--output-format", "json", "--no-ask-user", "--disable-builtin-mcps", "--disallow-temp-dir",
		"--no-auto-update", "--no-color", "--disable-client-telemetry",
		"--secret-env-vars=" + strings.Join(copilotTokenVars, ","), "--session-id", session}
	if model != "" {
		a = append(a, "--model", model)
	}
	allow, deny := []string{}, []string{"memory"}
	pick := func(on bool, tool string) {
		if on {
			allow = append(allow, tool)
		} else {
			deny = append(deny, tool)
		}
	}
	pick(agent, "read")
	pick(agent && write, "write")
	deny = append(deny, "shell", "shell(gh:*)", "shell(security:*)") // #81 H1: brez ukazov
	pick(agent && network, "url")
	for _, t := range allow {
		a = append(a, "--allow-tool", t)
	}
	for _, t := range deny {
		a = append(a, "--deny-tool", t)
	}
	return a
}

// copilotTokenVars: žetoni, ki jih copilot sprejme iz okolja; ukazom lupine jih skrije (--secret-env-vars).
var copilotTokenVars = []string{"COPILOT_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN"}

// copilotSessionFiles: datoteke stanja seje, ki jih copilot potrebuje za nadaljevanje (preverjeno s copilot 1.0.107);
// checkpoints, rewind-file-snapshots, files … ne gredo med zahtevami (R6).
var copilotSessionFiles = []string{"events.jsonl", "workspace.yaml"}

// copySession: le copilotSessionFiles, le navadne datoteke iz prave mape (ne povezave): brez sledenja povezavi
// (openMarker) in ista datoteka kot pri Lstat (R4). Napaka, če ni nobene.
func copySession(src, dst string) error {
	if di, err := os.Lstat(src); err != nil || !di.IsDir() {
		return errors.New("no session state")
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	n := 0
	for _, name := range copilotSessionFiles {
		p := filepath.Join(src, name)
		li, err := os.Lstat(p)
		if err != nil || !li.Mode().IsRegular() {
			continue
		}
		in, err := openMarker(p)
		if err != nil {
			continue
		}
		fi, err := in.Stat()
		if err != nil || !fi.Mode().IsRegular() || !os.SameFile(li, fi) {
			in.Close()
			continue
		}
		out, err := os.OpenFile(filepath.Join(dst, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err == nil {
			_, err = io.Copy(out, in)
			err = errors.Join(err, out.Close())
		}
		in.Close()
		if err != nil {
			return err
		}
		n++
	}
	if n == 0 {
		return errors.New("no session state")
	}
	return nil
}

// copilotPrepared: izvršljive datoteke (pot|velikost|čas), za katere je paket copilot razširjen.
var copilotPrepared sync.Map

// copilotPrepare: paket (~/.cache/copilot/pkg/<platforma>/<različica>) razširi copilot sam ob prvem zagonu nove različice;
// pod bwrap (predpomnilnik le za branje) ne more. Ob novi izvršljivi datoteki ali brez mape pkg enkrat »copilot --version«
// brez bwrap: uporabnikov program, brez navodila agenta in klica modela, svež COPILOT_HOME, brez žetona (R7).
// copilotCacheDir: paket Copilot CLI (koda, ki jo copilot --version razširi in naloži).
func copilotCacheDir() string {
	cache, _ := os.UserCacheDir()
	return filepath.Join(cache, "copilot")
}

// copilotCacheOverlaps (#26): dovoljene mape, ki vsebujejo paket Copilot ali so v njem (kot scratchOverlaps).
func copilotCacheOverlaps(allowed []string) []string {
	return scratchOverlaps(allowed, copilotCacheDir())
}

// copilotPrepare: pod bwrap brez omrežja (#26): podtaknjena koda v paketu ne vidi nastavitev, ključev, Scratch in
// omrežja; pisanje v paket, začasni COPILOT_HOME in začasno mapo zahteve (cwd).
func copilotPrepare(ctx context.Context, exe, home, cwd, cfgDir, scratch string, tmps []string) {
	if runtime.GOOS != "linux" {
		return // Windows: Copilot ni v škatli (outsideBox), paket razširi sam
	}
	real, err := filepath.EvalSymlinks(exe)
	if err != nil {
		real = exe
	}
	st, err := os.Stat(real)
	if err != nil {
		return
	}
	key := fmt.Sprintf("%s|%d|%d", real, st.Size(), st.ModTime().UnixNano())
	cache, _ := os.UserCacheDir()
	if _, done := copilotPrepared.Load(key); done {
		if _, err := os.Stat(filepath.Join(cache, "copilot", "pkg")); err == nil {
			return
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute) // razširitev ~200 MB
	defer cancel()
	os.MkdirAll(copilotCacheDir(), 0o700)
	os.MkdirAll(home, 0o700)
	env := append(agentEnvFor(os.Environ(), nil), "COPILOT_HOME="+home, "COPILOT_AUTO_UPDATE=false") // copilot --version: base list only
	name, args, done, err := agentWrap(exe, []string{"--version"}, agentMounts{cfgDir: cfgDir, rw: []string{copilotCacheDir(), home, cwd}, hide: scratch, tmps: tmps, noNet: true,
		cmdEnv: env, cwd: cwd})
	if err != nil {
		return
	}
	defer done()
	cmd := commandContext(ctx, name, args...)
	cmd.Dir = cwd
	cmd.Env = env
	if cmd.Run() == nil {
		copilotPrepared.Store(key, true)
	}
}

// copilotEvent: dogodek »--output-format json« (JSONL): odgovor (assistant.message z vsebino) ali korak (tool.*start).
func copilotEvent(line []byte) (text, step string) {
	var o struct {
		Type string `json:"type"`
		Data struct {
			Content  string `json:"content"`
			ToolName string `json:"toolName"`
			Name     string `json:"name"`
		} `json:"data"`
	}
	if json.Unmarshal(line, &o) != nil {
		return "", ""
	}
	switch {
	case o.Type == "assistant.message":
		return o.Data.Content, ""
	case strings.HasPrefix(o.Type, "tool.") && strings.HasSuffix(o.Type, "start"):
		n := o.Data.ToolName
		if n == "" {
			n = o.Data.Name
		}
		if n == "" {
			n = "tool"
		}
		return "", n
	}
	return "", ""
}

// codexStep: korak iz dogodka »codex exec --json« (ukaz ali vmesno sporočilo) za dnevnik; "" = brez koraka.
func codexStep(line []byte) string {
	var o struct {
		Type string `json:"type"`
		Item struct {
			Type, Command, Text string
		} `json:"item"`
	}
	if json.Unmarshal(line, &o) != nil {
		return ""
	}
	switch {
	case o.Type == "item.started" && o.Item.Type == "command_execution":
		cmd := o.Item.Command
		if i := strings.Index(cmd, "-lc '"); i >= 0 && strings.HasSuffix(cmd, "'") {
			cmd = cmd[i+5 : len(cmd)-1]
		}
		return "$ " + cmd[:min(len(cmd), 120)]
	case o.Type == "item.completed" && o.Item.Type == "agent_message":
		first, _, _ := strings.Cut(o.Item.Text, "\n")
		return first[:min(len(first), 120)]
	case o.Type == "item.started" && o.Item.Type != "" && o.Item.Type != "reasoning":
		return strings.ReplaceAll(o.Item.Type, "_", " ")
	}
	return ""
}

// codexThread: ID niti iz {"type":"thread.started","thread_id":…}.
func codexThread(line []byte) string {
	var o struct {
		Type     string `json:"type"`
		ThreadID string `json:"thread_id"`
	}
	if json.Unmarshal(line, &o) == nil && o.Type == "thread.started" {
		return o.ThreadID
	}
	return ""
}

// grokEvent: dogodek »streaming-json«: korak, besedilo, konec (ID seje) ali napaka.
type grokEvent struct {
	step, text, session, err string
	end, cancelled           bool // »end« (tudi brez ID seje); s stopReason »cancelled« je tek obstal (#121: ukaz brez odobritve)
}

func parseGrokEvent(line []byte) (grokEvent, bool) {
	var o map[string]any
	if json.Unmarshal(line, &o) != nil {
		return grokEvent{}, false
	}
	switch o["type"] {
	case "text":
		t, _ := o["data"].(string)
		return grokEvent{text: t}, true
	case "tool_call":
		in, _ := o["rawInput"].(map[string]any)
		arg := ""
		for _, k := range []string{"command", "target_file", "path", "target_directory", "query", "url"} {
			if v, ok := in[k].(string); ok {
				arg = v
				break
			}
		}
		title, _ := o["title"].(string)
		if title == "" {
			title = "tool"
		}
		return grokEvent{step: strings.TrimSpace(title + " " + arg[:min(len(arg), 120)])}, true
	case "end":
		id, _ := o["sessionId"].(string)
		return grokEvent{session: id, end: true, cancelled: o["stopReason"] == "cancelled"}, true
	case "error":
		m, _ := o["message"].(string)
		if m == "" {
			m = "grok error"
		}
		return grokEvent{err: m}, true
	}
	return grokEvent{}, false
}

// --- zahteve ---

// agentUnconfined: agent na tem prehodu ne teče v svojem imenskem prostoru PID (Linux brez bwrap); spremenljivka za teste.
var agentUnconfined = func(cfgDir string) bool { return runtime.GOOS == "linux" && !agentSandboxed(cfgDir) }

// agentFolder: sinhronizirana kopija mape odjemalca za agenta (le sync); st != 0 = odgovor že poslan.
func (s *server) agentFolder(w http.ResponseWriter, r *req, label, agent string) (dir, note string, readOnly bool, st int) {
	if p := runOf(r); p != nil && p.shared { // vprašal ga je drug agent: njegova mapa, brez novega prenosa
		return p.dir, nestedNote(p), p.readOnly, 0
	} else if p != nil { // L1: privzeta mapa prehoda ni deljena; tudi neposredno bi bila zavrnjena
		return "", "", false, writeError(w, r.rid, 400, "The folder "+r.h("x-claude-mini-cwd")+" is not shared with the gateway, so "+label+
			" agents cannot work in it (the asking agent works in the gateway's own folder)")
	}
	session, clientCwd := r.h("x-claude-mini-session"), r.h("x-claude-mini-cwd")
	share := s.hub.waitShare(r.Context(), session, r.owner(), r.h("x-claude-mini-share") == "1")
	switch {
	case share != nil && share.tree != nil:
		if r.h("x-claude-mini-ro") == "1" { // I4: pred WORKTREE-PUSH (deljena mapa worktree ni nikoli samo za branje)
			return "", "", false, writeError(w, r.rid, 400, readOnlyWorktree)
		}
		var refused string
		if dir, refused = s.hub.push(share, agent); refused != "" {
			return "", "", false, writeError(w, r.rid, 400, refused) // N1: končna, Claude Code je ne ponovi
		} else if dir == "" {
			return "", "", false, writeError(w, r.rid, 502, "Cloning "+clientCwd+" on the gateway failed (worktree mode; see minigw output and the gateway log)")
		}
		wt, branch, _, _, _ := s.hub.worktreeOf(r.h("x-claude-mini-session"), agent)
		gits, _ := s.hub.worktreeGits(wt)
		// #67: Copilot ima oznako peskovnika le pod bwrap (Linux); Codex prek profila, Grok v klonu le bere
		sandboxed := agent != "copilot" || runtime.GOOS == "linux" && !agentUnconfined(s.cfgDir)
		if runtime.GOOS == "windows" { // #68: ovoj git (minigw.exe kot git.exe) le v škatli MXC; Codex ni v njej
			sandboxed = windowsBox() && !outsideBox(agent)
		}
		return dir, worktreeNote(clientCwd, dir, branch, gits, sandboxed), false, 0
	case share != nil:
		if dir, _ = s.hub.push(share, agent); dir == "" {
			return "", "", false, writeError(w, r.rid, 502, "Syncing "+clientCwd+" to the gateway failed (see minigw output)")
		}
		return dir, syncNote(clientCwd, dir, share.readOnly, agent != "copilot"), share.readOnly, 0
	case s.hub.isRefused(session):
		return "", "", false, writeError(w, r.rid, 400, refusedDirect)
	case r.h("x-claude-mini-share") == "1":
		return "", "", false, writeError(w, r.rid, 400, "The folder "+clientCwd+" did not reach this gateway: see the minigw message when it started")
	}
	return "", "", false, writeError(w, r.rid, 400, "The folder "+clientCwd+" is not shared with the gateway, so "+label+" agents cannot work in it: "+
		"in that folder run minigw share add (or MINIGW_SHARE=1 for one run), then start minigw again")
}

// syncNote: navodilo agentu za sinhronizirano kopijo mape odjemalca (kot ClaudeCLI.mountNote na Macu).
func syncNote(clientCwd, dir string, readOnly, shell bool) string {
	return syncNoteBase(clientCwd, dir, readOnly) + " " + gitNote("sync", shell, readOnly) // #112: the git limits of the run
}

func syncNoteBase(clientCwd, dir string, readOnly bool) string {
	note := "The user's folder " + clientCwd + " (on their computer) is synced here as " + dir + ", your working directory: a local copy"
	if readOnly {
		return note + ". Map paths under " + clientCwd + " to it. The folder is shared read-only: do not try to create, change or delete files in it."
	}
	return note + " whose changed source files are copied back to the user when you finish. Map paths under " + clientCwd + " to it."
}

// workLevels (#45): zaupanje omejitve agenta (work) in načina seje; višje = manj zaupanja. chat in refused nimata mape.
var (
	workLevels = map[string]int{"": 0, "direct": 0, "sync": 1, "worktree": 2}
	modeLevels = map[string]int{"direct": 0, "native-direct": 0, "sync": 1, "native": 2, "worktree": 2}
)

// workCap: omejitev načina agenta `kind` (claude, codex, grok, copilot); "" = direct.
func (c serveConfig) workCap(kind string) string {
	switch kind {
	case "claude":
		return c.ClaudeWork
	case "codex":
		return c.Codex.Work
	case "grok":
		return c.Grok.Work
	case "copilot":
		return c.Copilot.Work
	}
	return ""
}

// cappedKinds (#60): agenti, ki v načinu seje mode zaradi omejitve (work) le berejo; odgovor na registracijo mape jih
// pove odjemalcu za začetno vrstico (starejši odjemalci polje prezrejo).
func (c serveConfig) cappedKinds(mode string) []string {
	lvl, ok := modeLevels[mode]
	if !ok {
		return nil
	}
	var kinds []string
	for _, k := range []string{"claude", "codex", "copilot", "grok"} {
		if lvl < workLevels[c.workCap(k)] {
			kinds = append(kinds, k)
		}
	}
	return kinds
}

// agentNames: imena agentov v sporočilih uporabniku.
var agentNames = map[string]string{"claude": "Claude CLI", "codex": "Codex", "grok": "Grok", "copilot": "Copilot"}

// capped (#45): način seje (iz deljenja na prehodu, ne iz glave) je nad omejitvijo agenta → vrne omejitev in pošlje
// opombo odjemalcu; agent tedaj le bere. Vgnezdeni klic: seja klicatelja, omejitev vprašanega agenta. "" = brez omejitve.
func (s *server) capped(r *req, kind string) string {
	cap := s.conf().workCap(kind)
	session := r.h("x-claude-mini-session")
	mode, _, _ := s.hub.sessionMode(session, r.owner(), kind)
	if lvl, ok := modeLevels[mode]; !ok || lvl >= workLevels[cap] {
		return ""
	}
	if !s.hub.firstCapNote(session, kind) {
		return cap
	}
	modes := map[string]string{"sync": "sync or worktree mode", "worktree": "worktree mode"}[cap]
	hint := "run minigw --minigw-work=" + cap
	if cap == "worktree" { // worktree mode needs a git repository
		hint = "in a git repository, " + hint
	}
	s.hub.note(session, "Mini Gateway lets "+agentNames[kind]+" change files only in "+modes+", so it only read the folder ("+hint+")")
	return cap
}

// cappedNote: navodilo agentu, ki zaradi omejitve le bere (sync: kopija samo za branje; vgnezdeni: mapa klicatelja).
func cappedNote(r *req, dir, note string) string {
	if runOf(r) != nil {
		return note + " The folder is read-only for you: do not try to create, change or delete files in it."
	}
	return syncNote(r.h("x-claude-mini-cwd"), dir, true, true)
}

// appliedLimits (#46a): omejitve, ki jih je izvajanje res uporabilo (zgodovina jih ne izračuna znova).
type appliedLimits struct {
	readOnly bool
	cap      string
}

// runAgent: Codex ali Grok za eno zahtevo; odgovor kot en besedilni blok (pri pretoku ping med čakanjem).
func (s *server) runAgent(w http.ResponseWriter, r *req, body map[string]any, k agentKind, model string) int {
	c := s.conf()
	ac := k.conf(c)
	if k.name == "copilot" && copilotUnsupported {
		w.Header().Set("x-should-retry", "false")
		return writeError(w, r.rid, 400, copilotUnsupportedMsg)
	}
	if !s.agentsAllowed(c, k.name) {
		hint := ""
		if k.name == "codex" && runtime.GOOS == "windows" { // #68: tudi s peskovnikom »elevated« (bere nastavitve prehoda)
			hint = "; Codex's own Windows sandbox can read the gateway's settings, so it does not replace this switch"
		}
		return writeError(w, r.rid, 403, k.bin+" needs \"Allow commands without a sandbox\" (Claude CLI settings) on this gateway (Windows, "+
			"or Linux without bwrap): it can read and change everything this user can, including the gateway's settings"+hint)
	}
	if why := s.coreRefusal(c, k.name); why != "" { // #106: next to the check above, at every launch
		return writeError(w, r.rid, 403, why)
	}
	if model != "" && !validAgentModel.MatchString(model) {
		return writeError(w, r.rid, 400, "Invalid model name")
	}
	exe, err := resolveAgent(k, ac.Executable)
	if err != nil || exe == "" {
		return writeError(w, r.rid, 503, k.bin+" not found on the gateway (install it or set its path in the settings)")
	}
	all := turns(body)
	if len(all) == 0 || all[len(all)-1].role != "user" {
		return writeError(w, r.rid, 400, "Last message must be from the user")
	}
	last, history := all[len(all)-1], all[:len(all)-1]
	tools, _ := body["tools"].([]any)
	agent := len(tools) > 0
	// Tudi pogovor brez orodij le v sinhronizirani mapi (M1): CLI ima orodja vedno; brez orodij teče samo za branje.
	if r.h("x-claude-mini-session") == "" {
		return writeError(w, r.rid, 400, k.prefix+" needs a synced folder: run minigw with MINIGW_WORK=sync in a project folder")
	}
	if why := chainRefusal(r, k.name); why != "" { // vprašani agent: globina in brez ponovitve vrste
		return writeError(w, r.rid, 403, why)
	}
	// worktree: Grok s pisanjem zavrne (besedilo kot na Macu); agent brez pisanja le bere v klonu (veje ne vrne).
	treeRun := s.hub.isWorktree(r.h("x-claude-mini-session"))
	if treeRun && k.name == "grok" && ac.canWrite(k) {
		return writeError(w, r.rid, 400, "Grok is not supported in worktree mode yet; rerun with minigw --minigw-work=sync …")
	}
	dir, note, readOnly, st := s.agentFolder(w, r, k.bin, k.name)
	if st != 0 {
		return st
	}
	cap := ""
	if agent { // #45: način seje nad omejitvijo agenta → le branje
		if cap = s.capped(r, k.name); cap != "" {
			note = cappedNote(r, dir, note)
			readOnly = true
		}
	}
	// --minigw-ro tudi brez mape le za branje
	readOnly = readOnly || r.h("x-claude-mini-ro") == "1"
	if readOnly && treeRun && runOf(r) == nil { // L2: kot na Macu (zahteva samo za branje; odjemalca je ne pošiljata)
		return writeError(w, r.rid, 400, readOnlyWorktree)
	}
	if treeRun && !ac.canWrite(k) { // agent brez pisanja: le branje v klonu, veje ne vrne
		name := map[string]string{"codex": "Codex", "copilot": "Copilot", "grok": "Grok"}[k.name]
		s.hub.note(r.h("x-claude-mini-session"), name+" may not write, so it only reads in the clone; no branch comes back")
		note, readOnly = worktreeReadOnlyNote(r.h("x-claude-mini-cwd"), dir), true
	}
	// #46a: zgodovina zapiše, kar je veljalo
	r.applied = &appliedLimits{readOnly: readOnly, cap: cap}
	s.boxNote(r, k.name)     // #68
	if c.askOthers(k.name) { // vrata izvajanja (startRun spodaj)
		// Absolutna pot: PATH izvajanja ne doseže ukazov v sandboxu Codex na Windows (»elevated« = drug uporabnik);
		// »minigw« iz PATH (askOnPath) je le za pravila Claude Code (askRules).
		note += "\n\n" + askNote(minigwExe(), false)
	} else {
		note += "\n\n" + noAskNote
	}
	if r.project != nil {
		note += "\n\n" + notesText(minigwExe(), false, notesReachable(c.askOthers(k.name), windowsBox() && !outsideBox(k.name)))
	}
	if k.name == "grok" && agent && !(ac.canWrite(k) && !readOnly) { // #121
		note += "\n\n" + grokNoShellNote
	} else if k.name == "grok" && agent && !treeRun && runtime.GOOS != "windows" { // #187
		note += "\n\n" + grokGitNote
	}
	prompt := note + "\n\n" + cliPrompt(history, last)
	checked := s.checkedAgentFolders(c, dir)
	extra := checked.paths() // L1, #26, #83
	write := ac.canWrite(k) && !readOnly
	// #81 (D1): Copilot le s prijavo copilot login uporabnika prehoda (kazalec v svež COPILOT_HOME), brez žetona in gh.
	var copilotConf []byte
	if k.name == "copilot" {
		var why string
		if copilotConf, why = copilotLogin(); why != "" {
			w.Header().Set("x-should-retry", "false")
			return writeError(w, r.rid, 503, why)
		}
		if ac.Commands && agent && write { // H1: ukazov ni (ukaz bi prebral prijavo iz shrambe ključev), shranjen true ne velja
			s.hub.note(r.h("x-claude-mini-session"), copilotNoCommands)
		}
	}
	scope := agentScope(k.name, r.owner(), r.h("x-claude-mini-cwd"), r.project) // 0.6.0: + user, project, epoch (serve_run.go)
	resume := ""
	if agent {
		if resume = s.sessions.get(transcriptKey(history, scope)); resume != "" {
			prompt = last.text
			if note != "" {
				prompt = note + "\n\n" + prompt
			}
		}
	}
	// M2: preveč točk priklopa (pinPaths): končna zavrnitev (400) pred replyWhenDone
	if wt, _, _, _, inTree := s.hub.worktreeOf(r.h("x-claude-mini-session"), k.name); inTree || runOf(r) != nil {
		if p := runOf(r); p != nil { // klon klicatelja
			wt = p.wt
		}
		if wt != "" {
			if !s.hub.worktreeIntact(wt) { // H2 (kot runCLI): git harnessa ne z .git, ki ga je zamenjal agent (tudi klicatelja)
				return writeError(w, r.rid, 400, "The agent's clone was changed (its .git was replaced): start a new conversation")
			}
			gits, _ := s.hub.worktreeGits(wt)
			if tooDeep(wt, gits) {
				return writeError(w, r.rid, 400, tooManyPins)
			}
			if why := foreignGit(wt, dir, gits); why != "" { // #61: pred vsakim zagonom harnessa (tudi v klonu klicatelja)
				return writeError(w, r.rid, 400, why)
			}
		}
	}
	// N1: brez bwrap (svoj imenski prostor PID) agent lahko preživi do finalize; klon z ugnezdenimi: končna zavrnitev (400)
	// pred replyWhenDone, kot pri Claude CLI (L6).
	if agentUnconfined(s.cfgDir) {
		wt, _, _, _, inTree := s.hub.worktreeOf(r.h("x-claude-mini-session"), k.name)
		if p := runOf(r); p != nil { // klon klicatelja
			wt, inTree = p.wt, p.wt != ""
		}
		if inTree {
			if why := s.hub.markUnconfined(wt, k.name); why != "" {
				return writeError(w, r.rid, 400, why)
			}
		}
	}
	if st := s.procSlot(w, r); st != 0 {
		return st
	}
	defer func() { <-s.procs }()
	ctx, cancel := context.WithTimeout(r.Context(), agentTimeout) // L5
	defer cancel()
	return s.replyWhenDone(w, r, body, func() (string, error) {
		step := func(st string) { s.activity.step(r.rid, relStep(st, dir, c.Scratch)) } // paths relative to the shared folder (#131)
		var text, thread string
		var err error
		tmp, err := os.MkdirTemp(c.scratch("tmp"), "req-*") // le ta zahteva (pod bwrap vidna namesto cele mape tmp)
		if err != nil {
			return "", err
		}
		defer os.RemoveAll(tmp)
		// N3: vsaka naprava ima svoje stanje CLI (seje, zgodovina); prijava je povezava na pravo datoteko.
		state, files, err := agentState(c.Scratch, k, r.owner(), r.project)
		if err != nil {
			return "", err
		}
		defer releaseHome(state) // F8
		runStart := time.Now()
		defer restoreAuth(state, k, runStart)
		m := agentMounts{checked: checked, cfgDir: s.cfgDir, state: state, envVar: strings.ToUpper(k.bin) + "_HOME", files: files, rw: append([]string{dir, tmp}, extra...),
			hide: c.Scratch, tmps: s.tempRoots(), temp: tmp, unboxed: outsideBox(k.name), // #68: Codex in Copilot nista v škatli
			env: agentKeyEnv(s.cfgDir, k.name)} // #68: ključ API le, če ga je uporabnik izbral; dom v škatli svež vsak tek
		if runtime.GOOS == "windows" && outsideBox(k.name) { // #68: začasne datoteke Codex in Copilot pod Scratch (tek)
			m.env = append(m.env, "TEMP="+tmp, "TMP="+tmp)
			if k.name == "copilot" { // razširjen paket (~265 MB, enkrat na različico) in predpomnilnik SDK pod Scratch
				pkg := c.scratch(filepath.Join("cache", "copilot"))
				if under(pkg, dir) || under(dir, pkg) { // L3 (kot R9): orodje write ne sme spremeniti paketa za naslednji zagon
					return "", errors.New("copilot: the session's folder overlaps Copilot's package cache (" + pkg + ")")
				}
				m.env = append(m.env, "COPILOT_CACHE_HOME="+pkg)
			}
		}
		if runtime.GOOS == "windows" && state != "" && k.name == "grok" && agentAPIKey(s.cfgDir, "grok") != "" {
			os.Remove(filepath.Join(state, "auth.json")) // izbran ključ API: prijava ne gre v škatlo
		}
		wt, _, maven, objects, inTree := s.hub.worktreeOf(r.h("x-claude-mini-session"), k.name)
		if p := runOf(r); p != nil { // klon klicatelja
			wt, maven, objects, inTree = p.wt, p.maven, p.objects, p.wt != ""
		}
		var treeEnv []string // L-N9a: kot Claude CLI (harness Codex, Grok in Copilot sam poganja git v klonu)
		gw := c.scratch("gitexec")
		gits, objs := s.hub.worktreeGits(wt)
		if len(objs) == 0 {
			objs = []string{objects}
		}
		var deps []string // #67: $MINIGW_DEPS in skupni predpomnilniki, le s pisanjem (sicer agent nima MINIGW_DEPS)
		if inTree {
			if treeEnv = worktreeClaudeEnv(wt, maven, filepath.Join(wt, ".build", "tmp"), gw, gits, k.name); treeEnv == nil {
				return "", errors.New("cannot prepare git for the agent's clone (git --exec-path); use sync")
			}
			if write { // #67 H1: mape za pisanje pod Scratch preverjene, preden nastane peskovnik
				var fixed []string
				if deps, fixed, err = grantDirs(wt); err != nil {
					s.log.Printf("%s worktree folders: %v", r.rid, err)
					return "", errors.New("the agent's folders on the gateway are not safe to use (see the gateway log): start a new conversation")
				}
				for _, f := range fixed {
					s.log.Printf("%s worktree: %s was not a folder of the gateway; made again", r.rid, f)
				}
				defer s.recheckGrants(r.rid, wt) // #73: po teku znova
				treeEnv = append(treeEnv, networkOffEnv(k.name, ac.Network)...)
			} else {
				treeEnv = slices.DeleteFunc(treeEnv, func(kv string) bool { return strings.HasPrefix(kv, "MINIGW_DEPS=") })
			}
		}
		run, runEnv := s.startRun(r, k.name, dir, readOnly, true, wt, maven, objects, tmp) // »May ask other models«; mapa je deljena (agentFolder); žeton v tmp zahteve
		defer run.stop()
		withTree := func(m agentMounts) agentMounts { // worktree: Maven agentov, objekti zrcala (branje), .git klona le za branje
			m.env, m.started, m.loopback = append(m.env, runEnv...), run.started, runLoopback(run) // #68: loopback le za vrata izvajanja
			if runEnv != nil {
				m.ro = append(m.ro, minigwExe())
			}
			if inTree {
				if write { // #68: koren klona (tudi .git za commit), ko je mapa podmapa
					m.rw = append(m.rw, wt)
				}
				m.rw, m.ro = append(append(m.rw, maven), deps...), append(append(m.ro, objs...), gw)
				m.pins = append(pinPaths(wt, gits), deps...) // L1, M2: .git vsakega klona in mape do ugnezdenih so točke priklopa (mv/rm: EBUSY); #67 H1: tudi mape pod Scratch
				for _, g := range gits {
					for _, d := range []string{"config", "hooks", "info", "commondir"} {
						m.protect = append(m.protect, filepath.Join(g, d))
					}
				}
				m.env = append(m.env, treeEnv...)
			}
			return m
		}
		if k.name == "copilot" {
			if resume == "" {
				resume = newUUID() // nova seja: svoj ID, da jo naslednja zahteva nadaljuje (--session-id)
			}
			cache, _ := os.UserCacheDir()
			m.ro = []string{filepath.Join(cache, "copilot")} // razširjen paket (Linux, pod bwrap)
			m.rw = []string{dir, tmp}                        // brez drugih dovoljenih map (M3)
			m.checked = nil
			// R9: mapa seje ne sme vsebovati paketa copilot (orodje write bi ga spremenilo za naslednji zagon brez bwrap).
			if pkg := filepath.Join(cache, "copilot"); pkg == dir || strings.HasPrefix(pkg, dir+string(filepath.Separator)) {
				return "", errors.New("copilot: the session's folder contains Copilot's package cache (" + pkg + ")")
			}
			if runtime.GOOS == "linux" { // #81: le Secret Service (posrednik), ne cela seja D-Bus
				addr, stop, err := copilotBusProxy(tmp)
				if err != nil {
					return "", err
				}
				defer stop()
				m.env = append(m.env, "DBUS_SESSION_BUS_ADDRESS="+addr)
			}
			m.env = append(m.env, copilotGitPins...)
			if !inTree { // #81 N1, N3: git copilota tudi v sync brez .git/config odjemalca; brez repozitorija (kot harness Codex)
				m.env = append(append(m.env, gitGuardEnv(k.name)...), "GIT_DIR="+os.DevNull, "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
				if runtime.GOOS == "linux" && gitExecWrap(gw) != "" { // ovoj git na PATH (brez posrednika D-Bus)
					m.env, m.ro = append(m.env, "PATH="+agentPath(gw)), append(m.ro, gw)
				}
			}
			if deps != nil && runtime.GOOS == "linux" && !agentUnconfined(s.cfgDir) { // #67: ves Copilot je v bwrap (ovoj git: init/clone v $MINIGW_DEPS)
				m.env = append(m.env, "MINIGW_SANDBOXED=1")
			}
			// C2: svež COPILOT_HOME vsake zahteve (hooki, nastavitve, zaupane mape prejšnjega zagona ne obstajajo); med
			// zahtevami ostane le stanje seje (brez povezav) v stanju naprave, ki ga bwrap ne vidi. M1: nikoli ~/.copilot (hooki, MCP, vtičniki, zaupane mape;
			// brez zaupane mape copilot v načinu -p hookov in MCP repozitorija ne naloži); iz nje le kazalec na prijavo (#81).
			if state == "" {
				return "", errors.New("copilot: no state folder for its fresh home")
			}
			store := filepath.Join(state, "sessions")
			m.state, m.files = filepath.Join(tmp, "home"), nil
			if copySession(filepath.Join(store, resume), filepath.Join(m.state, "session-state", resume)) != nil {
				os.MkdirAll(filepath.Join(m.state, "session-state"), 0o700)
				prompt = note + "\n\n" + cliPrompt(history, last) // stanja seje ni: ves pogovor
			}
			// #81: nov config.json le s kazalcem na prijavo (loggedInUsers, lastLoggedInUser); žeton prebere copilot sam
			if err := os.WriteFile(filepath.Join(m.state, "config.json"), copilotConf, 0o600); err != nil {
				return "", err
			}
			copilotPrepare(ctx, exe, filepath.Join(tmp, "prep"), tmp, s.cfgDir, c.Scratch, s.tempRoots())
			args := copilotArgs(agent, model, write, ac.Network, resume)
			var answer string
			err = s.runAgentProcess(ctx, r, exe, args, withTree(m), dir, prompt, func(line []byte) {
				t, st := copilotEvent(line)
				if t != "" {
					answer = t // odgovor je zadnje sporočilo agenta
				}
				if st != "" {
					s.log.Printf("%s step: %q", r.rid, st)
					step(st)
				}
			})
			text, thread = strings.TrimSpace(answer), resume
			if err == nil && agent && store != "" {
				next := filepath.Join(store, resume+".new-"+filepath.Base(tmp))
				if copySession(filepath.Join(m.state, "session-state", resume), next) == nil {
					os.RemoveAll(filepath.Join(store, resume))
					if os.Rename(next, filepath.Join(store, resume)) != nil {
						thread = "" // stanje ni shranjeno: naslednja zahteva začne znova
					}
				} else {
					thread = ""
				}
				os.RemoveAll(next)
			}
		} else if k.name == "codex" {
			out := filepath.Join(tmp, "codex.txt")
			var cgits, cdeny []string
			cpath := ""
			if inTree && runtime.GOOS != "windows" {
				cgits, cpath, cdeny = gits, agentPath(gw), scratchPaths(s.cfgDir) // #83
			}
			args := codexArgs(dir, append(extra, deps...), agent, out, model, write, ac.Network, resume, cgits, cpath, cdeny)
			if !inTree { // #187: the harness has no repository, its commands have the folder's
				m.env = append(m.env, agentHarnessGitEnv(dir)...)
				args = append(append(args[:len(args)-1:len(args)-1], codexHarnessExclude...), "-")
			}
			if runtime.GOOS == "windows" { // #68: nikoli namestitev z UAC iz teka prehoda
				if why := codexSandboxProblem(); why != "" {
					return "", errors.New(why)
				}
				if codexElevated() { // dodatna zaščita (~/.ssh, profil), ne odklene Codex
					args = append([]string{args[0], "-c", `windows.sandbox="elevated"`}, args[1:]...)
				}
			}
			var failure string
			err = s.runAgentProcess(ctx, r, exe, args, withTree(m), dir, prompt, func(line []byte) {
				if f := codexFailure(line); f != "" {
					failure = f
				}
				if t := codexThread(line); t != "" && thread == "" {
					thread = t
				}
				if st := codexStep(line); st != "" {
					s.log.Printf("%s step: %q", r.rid, st)
					if !codexMessage(line) { // besedilo agenta le v dnevnik
						step(st)
					}
				}
			})
			s.queueCodexQuota(state, thread) // rate_limits of this run's own session log, read off the response path (serve_quota.go)
			b, _ := os.ReadFile(out)
			text = strings.TrimSpace(string(b))
			if failure != "" && (err != nil || text == "") {
				return "", errors.New(failure)
			}
		} else {
			pf := filepath.Join(tmp, "prompt.txt")
			if err := os.WriteFile(pf, []byte(prompt), 0o600); err != nil {
				return "", err
			}
			args := grokArgs(dir, pf, s.cfgDir, agent, model, write, resume)
			if !inTree && runtime.GOOS != "windows" { // #187: the harness has no repository (grokGitNote)
				m.env = append(m.env, agentHarnessGitEnv(dir)...)
			}
			var answer, failure string
			var cancelledEnd bool
			var stderrTail string
			gm := withTree(m)
			gm.stderr = func(t string) { stderrTail = t }
			err = s.runAgentProcess(ctx, r, exe, args, gm, dir, "", func(line []byte) {
				e, ok := parseGrokEvent(line)
				switch {
				case !ok:
				case e.step != "":
					s.log.Printf("%s step: %q", r.rid, e.step)
					step(e.step)
					answer = "" // odgovor je besedilo po zadnjem orodju
				case e.err != "":
					failure = e.err
					cancel() // napaka konča tek: ne čakaj, da grok konča sam
				case e.end:
					thread, cancelledEnd = e.session, e.cancelled
				default:
					answer += e.text
				}
			})
			if failure != "" {
				return "", errors.New(failure)
			}
			text = strings.TrimSpace(answer)
			if err == nil && text == "" && cancelledEnd && ctx.Err() == nil && strings.Contains(stderrTail, grokApprovalMarker) { // #121: the same evidence as Swift: a cancelled end AND the text of the refusal
				return "", errors.New(grokNeedsApproval)
			}
		}
		if err != nil || text == "" {
			if err == nil {
				err = errors.New(k.bin + " gave no answer")
			}
			return "", err
		}
		if agent {
			run.stop() // I2: vprašanja drugim modelom se končajo pred prevzemom sprememb
			// vprašani agent: spremembe prenese klicatelj na koncu; L1: omejen (#45) ne prenese ničesar
			if runOf(r) == nil && (r.applied == nil || r.applied.cap == "") {
				if why := s.hub.syncBack(r.h("x-claude-mini-session"), k.name); why != "" { // spremembe agenta k odjemalcu pred odgovorom
					return "", pullError(why) // #82: ne kot dostavljeno, končna napaka
				}
			}
			if thread != "" {
				s.sessions.set(transcriptKey(append(slices.Clone(all), turn{"assistant", text}), scope), thread)
			}
		}
		return text, nil
	})
}

// agentAuthFiles: datoteke v pravi mapi CLI, na katere kaže stanje naprave (prijava, nastavitve, zaklep osvežitve).
func agentAuthFiles(k agentKind) (real string, names []string) {
	home, _ := os.UserHomeDir()
	if k.name == "codex" {
		if real = os.Getenv("CODEX_HOME"); real == "" {
			real = filepath.Join(home, ".codex")
		}
		return real, []string{"auth.json", "config.toml"}
	}
	if k.name == "copilot" { // M1: ne prave config.json (iz nje le kazalec na prijavo, copilotLogin, #81)
		return filepath.Join(home, ".copilot"), nil
	}
	if real = os.Getenv("GROK_HOME"); real == "" {
		real = filepath.Join(home, ".grok")
	}
	return real, []string{"auth.json", "auth.json.lock", "config.toml"}
}

// agentState: <scratch>/state/<naprava>/<cli> s povezavami na prave datoteke prijave (Codex piše auth.json na
// mestu, skozi povezavo: preverjeno s codex 0.167). Vrne mapo in prave datoteke za bwrap.
func agentState(scratch string, k agentKind, owner string, p *projectCtx) (string, []string, error) {
	// brez škatle (in Codex): kot prej, prave mape CLI. M1: Copilot vedno svoje stanje (svež COPILOT_HOME vsak tek, brez
	// hookov, MCP in zaupanih map iz ~\.copilot; brez zaupanja copilot hookov in MCP repozitorija ne naloži)
	// 0.6.0 (review M2): a run with a project never uses the shared real home (its rollout logs would hold notes that a
	// later run of another project, user or epoch could read): it gets its own home below, on Windows too.
	if sharedRealHome(runtime.GOOS, windowsBox(), k, p) {
		return "", nil, nil
	}
	sum := sha256.Sum256([]byte(owner))
	dir := filepath.Join(scratch, "state", hex.EncodeToString(sum[:8]), k.name)
	if p != nil {
		dir = projectStateDir(filepath.Join(scratch, "state", hex.EncodeToString(sum[:8])), k.name, p)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		releaseHome(dir)
		return "", nil, err
	}
	real, names := agentAuthFiles(k)
	if runtime.GOOS == "windows" { // #68: povezave zahtevajo pravice, trde ne prečkajo nosilcev: le kopija noter, nikoli nazaj
		// pred vsakim tekom vse drugo iz stanja ven (nastavitve, vtičniki, zaupane mape, ki jih je pustil prejšnji tek);
		// ostanejo le prijava, nastavitve in seje (-r nadaljuje sejo)
		ents, _ := os.ReadDir(dir)
		for _, e := range ents {
			if n := e.Name(); !slices.Contains(names, n) && n != "sessions" {
				os.RemoveAll(filepath.Join(dir, n))
			}
		}
		for _, n := range names {
			if strings.HasSuffix(n, ".lock") {
				continue
			}
			if err := authCopyIn(filepath.Join(real, n), filepath.Join(dir, n)); err != nil {
				releaseHome(dir)
				return "", nil, err
			}
		}
		return dir, nil, nil
	}
	var files []string
	for _, n := range names {
		src, dst := filepath.Join(real, n), filepath.Join(dir, n)
		var lerr error
		skip := false
		authLife.lock(src, func() { // R2: link, carry-back and replace of one real file under one lock
			if _, err := os.Stat(src); err != nil {
				skip = true
				return
			}
			if l, err := os.Readlink(dst); err == nil && l == src {
				return
			}
			if fi, err := os.Lstat(dst); err == nil {
				if fi.IsDir() {
					skip = true // not ours to remove
					return
				}
				if n == "auth.json" && fi.Mode().IsRegular() {
					carryBackLocked(dst, src, time.Time{}) // the CLI of an overlapping run replaced it: carried back, not unlinked
					if l, err := os.Readlink(dst); err == nil && l == src {
						return
					}
				}
			}
			os.Remove(dst) // F6: a file left by an earlier run (carried back or refused at its end) is the link again
			if lerr = os.Symlink(src, dst); lerr == nil && n == "auth.json" {
				authLife.setLinked(dst, src)
			}
		})
		if lerr != nil {
			releaseHome(dir)
			return "", nil, lerr
		}
		if !skip {
			files = append(files, src)
		}
	}
	return dir, files, nil
}

// maxAuthBytes: the largest auth.json that is carried back (a real one is a few KB).
const maxAuthBytes = 256 << 10

// mtimeSlack: dst was removed and linked under the lock, so any regular file there was written after the link; the slack only
// covers the coarse file clock of Linux.
const mtimeSlack = 50 * time.Millisecond

// restoreAuth: če je CLI auth.json zamenjal (zapis z rename namesto skozi povezavo), je ta novejša: v pravo mapo in
// spet povezava, da prava prijava ne zastari (osvežitveni žetoni se lahko zamenjajo).
// sec-fix F6 (as Router.restoreProjectAuth on the Mac): the file is written by the agent's CLI, which an agent can drive, so it is
// carried only when it is opened without following a link, a regular file of this user with no other name, at most maxAuthBytes,
// modified since `since` (this run) and a JSON object; written by a temporary file and rename; a link or folder at the real name is
// not touched. A file that fails is dropped and the link made again, so it is not the login of the next run.
func restoreAuth(dir string, k agentKind, since time.Time) {
	if dir == "" {
		return
	}
	real, _ := agentAuthFiles(k)
	if runtime.GOOS == "windows" { // #68: iz škatle nikoli nič nazaj
		return
	}
	dst, src := filepath.Join(dir, "auth.json"), filepath.Join(real, "auth.json")
	authLife.lock(src, func() { carryBackLocked(dst, src, since) })
}

// authLife (R2): one lock per real auth file for its whole lifecycle, and what the link of each home was made from.
type authLifeT struct {
	mu     sync.Mutex
	locks  map[string]*sync.Mutex
	linked map[string]linkedAuth
}

var authLife = &authLifeT{locks: map[string]*sync.Mutex{}, linked: map[string]linkedAuth{}}

type linkedAuth struct {
	gen authGen
	at  time.Time
}

func (a *authLifeT) lock(real string, f func()) {
	a.mu.Lock()
	l := a.locks[real]
	if l == nil {
		l = &sync.Mutex{}
		a.locks[real] = l
	}
	a.mu.Unlock()
	l.Lock()
	defer l.Unlock()
	f()
}

// setLinked records the generation of the real file a home's link was just made from (under the real file's lock).
func (a *authLifeT) setLinked(home, real string) {
	a.mu.Lock()
	a.linked[home] = linkedAuth{fileGen(real), time.Now()}
	a.mu.Unlock()
}

// carryBackLocked: the carry-back of dst (the home's auth.json) to src (the real one); the caller holds the lock of src. Only a regular
// file that passes readCarriable and parses as a JSON object, and only when the real file is still the generation the link was made
// from (a newer real login, written by another run, stays); anything else is dropped and the link made again.
func carryBackLocked(dst, src string, since time.Time) {
	if fi, err := os.Lstat(dst); err != nil || !fi.Mode().IsRegular() {
		return // still the link (or a link planted: never followed)
	}
	authLife.mu.Lock()
	linked, known := authLife.linked[dst]
	authLife.mu.Unlock()
	drop := func() {
		os.Remove(dst)
		os.Symlink(src, dst)
		authLife.setLinked(dst, src)
	}
	if !known {
		drop()
		return
	}
	if at := linked.at.Add(-mtimeSlack); at.After(since) { // a file written at once after the link: Linux stamps mtime from a coarse clock (up to ~10 ms behind time.Now)
		since = at
	}
	b, ok := readCarriable(dst, since)
	var obj map[string]any
	if !ok || json.Unmarshal(b, &obj) != nil || obj == nil {
		drop()
		return
	}
	if fileGen(src) != linked.gen { // a newer real login (another run, another home): it stays, ours is dropped
		drop()
		return
	}
	if fi, err := os.Lstat(src); err == nil && !fi.Mode().IsRegular() { // a link or folder at the real name
		drop()
		return
	}
	if writeFileAtomic(src, b) != nil {
		drop()
		return
	}
	os.Chmod(src, 0o600)
	drop() // the link again; the generation is the one just written
}

// readCarriable: the bytes of a small regular file of this user (one name, modified since `since`), opened without following a link.
func readCarriable(path string, since time.Time) ([]byte, bool) {
	f, err := openNoFollow(path)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !ownedSingleLink(fi) || fi.Size() > maxAuthBytes || fi.ModTime().Before(since) {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, maxAuthBytes+1))
	if err != nil || len(b) > maxAuthBytes {
		return nil, false
	}
	return b, true
}

// agentTimeout: najdaljši tek Codex ali Grok za eno zahtevo.
var agentTimeout = 30 * time.Minute

// runAgentProcess: proces z navodili na stdin, vsaka vrstica stdout v onLine; prekinitev odjemalca ali rok ga ustavi.
// Stderr gre le v dnevnik (I1): odjemalec dobi kratko sporočilo.
// maxAgentLine: največja vrstica izhoda agenta (JSONL).
const maxAgentLine = 1 << 20

// procSlot: mesto med največ 6 procesi agentov (s.procs; sprosti ga klicatelj). Vprašani agent (M1) ne čaka: mesto
// drži njegov klicatelj, čakanje bi lahko zaklenilo vse, zato 429, ko jih ni.
func (s *server) procSlot(w http.ResponseWriter, r *req) int {
	if runOf(r) != nil {
		select {
		case s.procs <- struct{}{}:
			return 0
		default:
			return writeError(w, r.rid, 429, "The gateway already runs its maximum of agents; ask again later")
		}
	}
	select {
	case s.procs <- struct{}{}:
		return 0
	case <-r.Context().Done():
		return 499
	}
}

func (s *server) runAgentProcess(ctx context.Context, r *req, exe string, args []string, m agentMounts, dir, stdin string, onLine func([]byte)) error {
	env := append(agentEnvFor(os.Environ(), s.conf().AgentEnv), m.env...) // #125: allowlist, then the run's own variables
	if runtime.GOOS == "windows" && m.state == "" && m.envVar == "CODEX_HOME" {
		if home := os.Getenv("CODEX_HOME"); home != "" {
			env = append(env, "CODEX_HOME="+home)
		}
	}
	if m.state != "" {
		env = append(env, m.envVar+"="+m.state)
	}
	held, err := m.checked.open()
	if err != nil {
		return err
	}
	defer closeFolders(held)
	m.cmdEnv, m.cwd = env, dir
	name, args, done, err := agentWrap(exe, args, m) // Linux: domača mapa in mapa nastavitev skriti (bwrap), če je na voljo; Windows: škatla MXC
	if err != nil {
		return err
	}
	defer done()
	var extraFiles []*os.File
	if runtime.GOOS == "linux" && name != exe {
		args, extraFiles = pinAllowedBinds(s.cfgDir, args, m.checked, held)
	}
	cmd := commandContext(ctx, name, args...)
	cmd.ExtraFiles = extraFiles
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = strings.NewReader(stdin)
	stderr := &tailBuffer{}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err == nil {
		err = m.checked.verify()
		if err == nil {
			s.dispatched(r) // the agent process starts (usage event)
			err = startAgent(cmd)
		} // Windows: Job agentov (tudi proces v škatli, otrok wxc-exec); Linux: pomočnik subreaper (peer check)
	}
	if err != nil {
		return err
	}
	if m.started != nil {
		m.started(cmd.Process.Pid)
	}
	s.agentsRunning.Add(1)
	defer s.agentsRunning.Add(-1)
	defer context.AfterFunc(ctx, func() { stdout.Close() })() // N1: branje konča tudi, ko vnuk še drži stdout
	br := bufio.NewReader(stdout)
	var line []byte
	skip := false // L4: vrstica nad maxAgentLine se zavrže (pomnilnik)
	for {
		chunk, err := br.ReadSlice('\n')
		if !skip {
			if line = append(line, chunk...); len(line) > maxAgentLine {
				line, skip = nil, true
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if len(line) > 0 {
			onLine(line)
		}
		line, skip = nil, false
		if err != nil {
			break
		}
	}
	werr := cmd.Wait()
	if err := stopAgentTree(cmd); err != nil { // Windows: drevo teka ubito, preden klicatelj prevzame spremembe; sicer jih ne prevzame
		s.log.Printf("%s %s: %v", r.rid, filepath.Base(exe), err)
		return fmt.Errorf("%s: its processes did not stop after the run, so the gateway did not take its changes; details are in the gateway log, request %s", filepath.Base(exe), r.rid)
	}
	if err := werr; err != nil {
		tail := strings.TrimSpace(stderr.String())
		if tail != "" {
			s.log.Printf("%s %s stderr: %s", r.rid, filepath.Base(exe), tail[max(0, len(tail)-2000):])
		}
		if agentLimit(tail) { // stderr sam ostane v dnevniku, odjemalec dobi le stalno besedilo
			return fmt.Errorf("%s: usage or rate limit reached; details are in the gateway log, request %s", filepath.Base(exe), r.rid)
		}
		if ctx.Err() == context.DeadlineExceeded {
			return fmt.Errorf("%s stopped after %v", filepath.Base(exe), agentTimeout)
		}
		return fmt.Errorf("%s failed (%v); details are in the gateway log, request %s", filepath.Base(exe), err, r.rid)
	}
	if m.stderr != nil {
		m.stderr(strings.TrimSpace(stderr.String()))
	}
	return nil
}

// relStep: a step of an agent for the client: the shared folder's path made relative, any other path under the gateway's
// scratch folder hidden (the client must not learn where the gateway keeps its files).
func relStep(st, dir, scratch string) string {
	for _, sep := range []string{"/", `\`} {
		if dir != "" {
			st = strings.ReplaceAll(st, strings.TrimRight(dir, `/\`)+sep, "")
		}
	}
	if scratch != "" {
		st = strings.ReplaceAll(st, strings.TrimRight(scratch, `/\`), "…")
	}
	return st
}

// agentHeadDelay: pri pretoku glava 200 šele po tem času (nato ping vsakih 10 s). Napaka prej (omejitev agenta) je pravi
// status HTTP z x-should-retry: false; po glavi je le dogodek SSE »error«, na katerega Claude Code ponovi zahtevo brez
// pretoka. Testi: krajši.
var agentHeadDelay = 30 * time.Second

// replyWhenDone: ponudnik brez pretoka (Codex, Grok): pri pretoku glava, message_start in ping šele po agentHeadDelay,
// nato cel odgovor (kot Router.replyWhenDone).
func (s *server) replyWhenDone(w http.ResponseWriter, r *req, body map[string]any, work func() (string, error)) int {
	model, _ := body["model"].(string)
	idb := make([]byte, 16)
	rand.Read(idb)
	t := &translator{model: model, id: fmt.Sprintf("msg_%x", idb)}
	stream := body["stream"] == true
	var mu sync.Mutex
	headSent := false
	var pending []byte // steps before the head (#131): sent with it, so an early error is still a real HTTP status
	send := func(b []byte) {
		mu.Lock()
		defer mu.Unlock()
		if !headSent {
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("x-should-retry", "false")
			w.Header().Set("Cache-Control", "no-cache")
			w.Header().Set("request-id", r.rid)
			w.WriteHeader(200)
			w.Write(t.start())
			w.Write(pending)
			headSent = true
		}
		w.Write(b)
		http.NewResponseController(w).Flush()
	}
	if stream { // each step of the agent to the client as it happens (minigw shows it as a progress line)
		s.activity.onStep(r.rid, func(st string) {
			mu.Lock()
			b := t.stepMark(st)
			if !headSent {
				pending = append(pending, b...)
				mu.Unlock()
				return
			}
			mu.Unlock()
			send(b)
		})
		defer s.activity.onStep(r.rid, nil)
	}
	done, stopped := make(chan struct{}), make(chan struct{})
	if stream {
		go func() {
			defer close(stopped)
			wait := agentHeadDelay
			for {
				select {
				case <-time.After(wait):
					send(t.keepalive())
					wait = keepaliveEvery
				case <-done:
					return
				}
			}
		}()
	} else {
		close(stopped)
	}
	text, err := work()
	close(done)
	<-stopped
	if r.Context().Err() != nil {
		return 499
	}
	if err != nil {
		s.log.Printf("%s %s failed: %v", r.rid, model, err)
		r.fail(agentErrKind(err.Error()))
		status, msg := classifyAgentError(err.Error())
		if _, early := w.(*earlyWriter); stream && (headSent || early) { // napaka bo dogodek SSE; #121: vsaka napaka agenta je končna (ponovitev brez pretoka ne zažene agenta znova)
			s.noteFinal(r, model, status, msg, body)
		}
		if headSent {
			send(sse("error", map[string]any{"type": "error", "error": map[string]string{"type": errType(status), "message": msg}}))
			return status
		}
		// HPX360: agent je tekel in padel; ponovitev Claude Code bi ga zagnala znova (po glavi je napaka že brez ponovitve)
		w.Header().Set("x-should-retry", "false")
		return writeAgentError(w, r.rid, status, msg)
	}
	s.clearLimit(r, model, body) // #121: uspeh zbriše spomin na napako te zahteve
	t.usage = map[string]any{"output_tokens": float64(len(text) / 4)}
	r.tokenSource = "estimated" // Codex, Grok and Copilot report no counts: the output is estimated from its length
	if stream {
		send(append(t.emit(text), t.finish()...))
		return 200
	}
	t.emit(text)
	return writeJSON(w, r.rid, 200, t.message())
}

// agentsAllowed: brez sandboxa, ki skrije skrivnosti routerja (Windows; Linux brez delujočega bwrap), Codex in Grok
// bereta in pišeta vse, kar uporabnik: le z izrecnim allowUnsandboxedBash, v vsakem načinu (H1, R3).
// #68: Codex in Copilot na Windows ne tečeta v škatli MXC (outsideBox). Codexov peskovnik »elevated« bere
// večino profila, tudi %APPDATA%\minigw (admin.secret, serve.json; HPX360), zato Codex tam le z izrecnim dovoljenjem.
// copilotUnsupported (0.5.24, lastnik): Copilot na prehodu Windows ni podprt. V škatli MXC se ne zažene (outsideBox),
// zunaj nje pa bi potreboval ~\.copilot (prijava copilot login je v shrambi poverilnic s ključem, ki ga ne poznamo, ob
// hookih, MCP in zaupanih mapah, M1). Ni na seznamu modelov, vklop in zahteve so zavrnjeni. Spremenljivka za teste.
var copilotUnsupported = runtime.GOOS == "windows"

const copilotUnsupportedMsg = "Copilot is not supported on a Windows gateway in this version"

func (s *server) agentsAllowed(c serveConfig, kind string) bool {
	if outsideBox(kind) && runtime.GOOS == "windows" {
		return c.AllowUnsandboxedBash
	}
	return agentSandboxed(s.cfgDir) || c.AllowUnsandboxedBash
}

// codexElevated (#68): Codex ima nastavljen svoj peskovnik Windows »elevated« (enkratni »codex sandbox setup
// --elevated« kot skrbnik): [windows] sandbox = "elevated" v config.toml in mapa .sandbox-secrets (gesla uporabnikov
// peskovnika) v CODEX_HOME. Ta peskovnik ukazom ne da brati ~/.ssh in pisati v profil (HPX360, 2026-11-10).
func codexElevated() bool {
	real, _ := agentAuthFiles(codexKind)
	b, err := os.ReadFile(filepath.Join(real, "config.toml"))
	if err != nil || !tomlElevated(string(b)) {
		return false
	}
	st, err := os.Stat(filepath.Join(real, ".sandbox-secrets"))
	return err == nil && st.IsDir()
}

// codexSandboxProblem (#68): config.toml zahteva »elevated«, peskovnik pa ni nastavljen (ni .sandbox-secrets): Codex bi
// iz teka prehoda sprožil UAC (nihče ga ne potrdi: »error 1223«). "" = v redu.
func codexSandboxProblem() string {
	real, _ := agentAuthFiles(codexKind)
	b, err := os.ReadFile(filepath.Join(real, "config.toml"))
	if err != nil || !tomlElevated(string(b)) || codexElevated() {
		return ""
	}
	return "Codex's elevated Windows sandbox is not set up on the gateway: run codex sandbox setup --elevated once at the gateway PC (as administrator)"
}

// tomlElevated: [windows] sandbox = "elevated" ali windows.sandbox = "elevated" (preprosto branje TOML, brez tabel v vrstici).
func tomlElevated(toml string) bool {
	section := ""
	for _, l := range strings.Split(toml, "\n") {
		l = strings.TrimSpace(l)
		if l == "" || strings.HasPrefix(l, "#") {
			continue
		}
		if strings.HasPrefix(l, "[") {
			section = strings.TrimSpace(strings.Trim(l, "[]"))
			continue
		}
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if i := strings.Index(v, "#"); i >= 0 {
			v = strings.TrimSpace(v[:i])
		}
		if (section == "windows" && k == "sandbox" || section == "" && k == "windows.sandbox") && strings.Trim(v, `"'`) == "elevated" {
			return true
		}
	}
	return false
}

// agentModelList: claude-codex in claude-codex-<model> (vklopljeni), enako za Grok; le vklopljen agent z najdenim CLI.
func (s *server) agentModelList(k agentKind) []map[string]any {
	c := s.conf()
	ac := k.conf(c)
	exe, _ := resolveAgent(k, ac.Executable)
	if !ac.Enabled || exe == "" || !s.agentsAllowed(c, k.name) || k.name == "copilot" && copilotUnsupported {
		return nil
	}
	label := map[string]string{"codex": "Codex CLI", "grok": "Grok CLI", "copilot": "Copilot CLI"}[k.name]
	run := map[string]string{"codex": "codex exec", "grok": "grok -p", "copilot": "copilot -p"}[k.name]
	out := []map[string]any{{"type": "model", "id": k.prefix, "display_name": strings.SplitN(label, " ", 2)[0] + " · " + label,
		"description": run + " · default model · tools in your synced folder", "created_at": "2026-01-01T00:00:00Z"}}
	if k.name == "copilot" { // ni seznama modelov: le našteti
		for _, m := range ac.Models {
			out = append(out, map[string]any{"type": "model", "id": k.prefix + "-" + m, "display_name": m + " · " + label,
				"description": run + " · " + m + " · tools in your synced folder", "created_at": "2026-01-01T00:00:00Z"})
		}
		return out
	}
	for _, m := range agentCatalog(k, exe, c.scratch("tmp")) {
		if !ac.modelEnabled(m.Slug) {
			continue
		}
		win := ""
		if m.Window > 0 {
			win = fmt.Sprintf(" · %dK", m.Window/1000)
		}
		out = append(out, map[string]any{"type": "model", "id": k.prefix + "-" + m.Slug, "display_name": m.Name + " · " + label,
			"description": run + " · " + m.Slug + win + " · tools in your synced folder", "created_at": "2026-01-01T00:00:00Z"})
	}
	return out
}

// codexFailure: sporočilo iz {"type":"error","message":…} ali {"type":"turn.failed","error":{"message":…}}.
func codexFailure(line []byte) string {
	var e struct {
		Type    string `json:"type"`
		Message string `json:"message"`
		Error   struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(line, &e) != nil {
		return ""
	}
	switch e.Type {
	case "error":
		return e.Message
	case "turn.failed":
		return e.Error.Message
	}
	return ""
}

var agentLimits = []string{"usage limit", "rate limit", "quota", "too many requests", "payment required", "spending-limit", "out of credits",
	"hit your", "reached your", "out of usage", "spend limit"}

func agentLimit(msg string) bool {
	low := strings.ToLower(msg)
	for _, k := range agentLimits {
		if strings.Contains(low, k) {
			return true
		}
	}
	return false
}

// noteLimit: omejitev agenta, sporočena kot dogodek SSE (glava 200 je bila že poslana): Claude Code na tako napako takoj
// ponovi zahtevo brez pretoka; recentLimit ji 60 s odgovori z istim 429 brez novega zagona CLI.
func (s *server) noteLimit(r *req, model string, status int, msg string, body map[string]any) {
	if status == 429 {
		s.noteFinal(r, model, status, msg, body)
	}
}

// noteFinal (#82): končna napaka po glavi (omejitev, neprevzeto delo agenta): ponovitev brez pretoka dobi isti status z
// x-should-retry: false namesto novega zagona agenta (sicer bi se njegove spremembe uveljavile dvakrat). #121: ključ ima prstni odtis zahteve
// (brez »stream«), uspeh vnos zbriše, vnosov je največ maxLimitHits.
const maxLimitHits = 128

func (s *server) noteFinal(r *req, model string, status int, msg string, body map[string]any) {
	now := time.Now()
	s.limitsMu.Lock()
	defer s.limitsMu.Unlock()
	if s.limits == nil {
		s.limits = map[string]limitHit{}
	}
	for k, v := range s.limits { // stari vnosi
		if now.Sub(v.at) > time.Minute {
			delete(s.limits, k)
		}
	}
	for len(s.limits) >= maxLimitHits {
		oldest, first := "", true
		for k, v := range s.limits {
			if first || v.at.Before(s.limits[oldest].at) {
				oldest, first = k, false
			}
		}
		delete(s.limits, oldest)
	}
	s.limits[limitKey(r, model, body)] = limitHit{msg, now, status}
}

// clearLimit: uspeh zbriše spomin na napako iste zahteve.
func (s *server) clearLimit(r *req, model string, body map[string]any) {
	s.limitsMu.Lock()
	delete(s.limits, limitKey(r, model, body))
	s.limitsMu.Unlock()
}

// recentLimit: nedavna končna napaka za to zahtevo (enkrat; le zahteva brez pretoka).
func (s *server) recentLimit(r *req, model string, body map[string]any) (string, int, bool) {
	k := limitKey(r, model, body)
	s.limitsMu.Lock()
	v, ok := s.limits[k]
	delete(s.limits, k)
	s.limitsMu.Unlock()
	if !ok || time.Since(v.at) > time.Minute {
		return "", 0, false
	}
	return v.msg, v.status, true
}

type limitHit struct {
	msg    string
	at     time.Time
	status int
}

// pullError (#82): minigw dela agenta ni prevzel; končna napaka (Claude Code agenta ne sme zagnati znova).
type pullError string

func (e pullError) Error() string { return string(e) }

// limitKey (#121): model, naprava, seja, mapa in prstni odtis zahteve brez prenosne zastavice »stream« (ponovitev pretočne zahteve ima isto vsebino).
func limitKey(r *req, model string, body map[string]any) string {
	b := make(map[string]any, len(body))
	for k, v := range body {
		if k != "stream" {
			b[k] = v
		}
	}
	data, _ := json.Marshal(b)
	sum := sha256.Sum256(data)
	return model + "|" + r.owner() + "|" + r.h("x-claude-mini-session") + "|" + r.h("x-claude-mini-cwd") + "|" + hex.EncodeToString(sum[:12])
}

var apiErrorPrefix = regexp.MustCompile(`^API error \(status \d+[^)]*\):\s*`)

// agentMessage: besedilo napake CLI brez ovoja: JSON {"message":…}, {"error":{"message":…}} ali {"error":"…"} (tudi za
// predpono, npr. »Internal error: {…}«, in ovoj v ovoju) ter brez »API error (status 402 …):«; sicer vrstica, kot je.
// Brez kontrolnih in oblikovnih znakov (clean): JSON \u001b bi sicer postal pravi ESC v terminalu odjemalca (L4).
func agentMessage(raw string) string {
	msg := strings.TrimSpace(raw)
	for range 3 {
		i, j := strings.Index(msg, "{"), strings.LastIndex(msg, "}")
		if i < 0 || j < i {
			break
		}
		var o map[string]any
		if json.Unmarshal([]byte(msg[i:j+1]), &o) != nil {
			break
		}
		m, _ := o["message"].(string)
		if e, ok := o["error"].(map[string]any); ok && m == "" {
			m, _ = e["message"].(string)
		} else if e, ok := o["error"].(string); ok && m == "" {
			m = e
		}
		if strings.TrimSpace(m) == "" {
			break
		}
		msg = strings.TrimSpace(m)
	}
	return apiErrorPrefix.ReplaceAllString(clean(msg), "")
}

// classifyAgentError: napaka agenta za odjemalca: omejitev porabe, kvote ali kreditov je 429 rate_limit_error (Claude
// Code jo sporoči, ne ponavlja kot začasno 502), sicer 502; sporočilo brez poti in žetonov (besed s / ali \, razen
// http(s) naslovov; ID zahteve req_… ostane), krajše od 300 znakov.
func classifyAgentError(raw string) (int, string) {
	var words []string
	for _, w := range strings.Fields(agentMessage(raw)) {
		url := strings.HasPrefix(w, "http://") || strings.HasPrefix(w, "https://")
		if !strings.HasPrefix(w, "req_") && !url && (strings.ContainsAny(w, `/\`) || strings.HasPrefix(w, "~") || utf8.RuneCountInString(w) >= 32) {
			continue
		}
		words = append(words, w)
	}
	msg := strings.Join(words, " ")
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300])
	}
	if agentLimit(raw) { // tudi ovoj (»Payment Required«)
		return 429, msg
	}
	if raw == grokNeedsApproval { // #121: zavrnitev, ki se ponovi, ne začasen 502
		return 400, raw
	}
	return 502, msg
}

// writeAgentError: napaka agenta; 429 zaradi omejitve agenta ima x-should-retry: false (Claude Code ga ponavlja
// drugače), prehodni 429 (zasedeno) ga nima.
func writeAgentError(w http.ResponseWriter, rid string, status int, msg string) int {
	if status == 429 {
		w.Header().Set("x-should-retry", "false")
	}
	return writeError(w, rid, status, msg)
}

// maxProjectHomes: project homes kept per device; the oldest go first.

// projectStateDir (M2): <device state>/proj/<user>-<project>-e<epoch>/<cli>; the key is coreapi's agent-home. A run of
// another user, project or epoch gets another folder, so it never sees a transcript written under notes of the first.
// Homes of the same user and project from older epochs are dead (their conversations are never resumed) and are
// removed here, and the folder is bounded by age.
func projectStateDir(devDir, kind string, p *projectCtx) string {
	h := coreapi.AgentHome(coreapi.AgentHomeRequest{Kind: kind, User: p.user, Project: p.project, Epoch: p.epoch})
	root := filepath.Join(devDir, "proj")
	dir := filepath.Join(root, h.DirName, kind)
	holdHome(dir) // F8: held before the prune (and until releaseHome at the end of the run): the prune never removes the home of a run that is going
	pruneProjectHomes(root, h, p)
	return dir
}

// homes (sec-fix F8, R3): the project homes of the runs that are going (path -> runs), and the project folders a prune is deleting.
// "Pick a folder for deletion" (removeHomeIfIdle) and "hold a home" (holdHome) are one transaction under one lock: a prune skips a
// folder with a held home, and a hold in a folder that is being deleted waits until the deletion has finished (and gets a fresh home).
var homes = struct {
	mu      sync.Mutex
	cond    *sync.Cond
	n       map[string]int
	deleted map[string]bool
}{n: map[string]int{}, deleted: map[string]bool{}}

func init() { homes.cond = sync.NewCond(&homes.mu) }

// pruneHook (tests): between the claim and the deletion.
var pruneHook func()

func holdHome(dir string) { // dir = <root>/<dirName>/<cli>
	homes.mu.Lock()
	defer homes.mu.Unlock()
	for homes.deleted[filepath.Dir(dir)] {
		homes.cond.Wait()
	}
	homes.n[dir]++
}

// releaseHome: a no-op for a folder that is not held (a run without a project).
func releaseHome(dir string) {
	homes.mu.Lock()
	if homes.n[dir] > 1 {
		homes.n[dir]--
	} else {
		delete(homes.n, dir)
	}
	homes.mu.Unlock()
}

func homeBusy(root, name string) bool {
	homes.mu.Lock()
	defer homes.mu.Unlock()
	for d := range homes.n {
		if strings.HasPrefix(d, filepath.Join(root, name)+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// removeHomeIfIdle removes the project folder root/name unless a home in it is held; true = removed.
func removeHomeIfIdle(root, name string) bool {
	dir := filepath.Join(root, name)
	homes.mu.Lock()
	if homes.deleted[dir] {
		homes.mu.Unlock()
		return false
	}
	for d := range homes.n {
		if strings.HasPrefix(d, dir+string(filepath.Separator)) {
			homes.mu.Unlock()
			return false
		}
	}
	homes.deleted[dir] = true
	homes.mu.Unlock()
	if pruneHook != nil {
		pruneHook()
	}
	os.RemoveAll(dir)
	homes.mu.Lock()
	delete(homes.deleted, dir)
	homes.cond.Broadcast()
	homes.mu.Unlock()
	return true
}

func pruneProjectHomes(root string, h coreapi.AgentHomeReply, p *projectCtx) {
	ents, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type home struct {
		name string
		at   time.Time
	}
	var live []home
	for _, e := range ents {
		n := e.Name()
		if n == h.DirName || homeBusy(root, n) {
			continue
		}
		if ep, ok := strings.CutPrefix(n, h.Prefix); ok { // same user and project: another epoch
			if v, err := strconv.ParseInt(ep, 10, 64); err == nil && v < h.Epoch {
				removeHomeIfIdle(root, n)
				continue
			}
		}
		if fi, err := e.Info(); err == nil {
			live = append(live, home{n, fi.ModTime()})
		}
	}
	if len(live) >= h.MaxHomes {
		slices.SortFunc(live, func(a, b home) int { return a.at.Compare(b.at) })
		need := len(live) - h.MaxHomes + 1 // R3: one that turned busy meanwhile is skipped and the next oldest goes instead
		for _, x := range live {
			if need > 0 && removeHomeIfIdle(root, x.name) {
				need--
			}
		}
	}
}

// sharedRealHome: does this run use the CLI's real home (no state folder of its own)? Only on Windows, only Codex and
// (without the MXC box) Grok, and never for a run with a project (M2).
func sharedRealHome(goos string, box bool, k agentKind, p *projectCtx) bool {
	return goos == "windows" && p == nil && (!box && k.name != "copilot" || k.name == "codex")
}
