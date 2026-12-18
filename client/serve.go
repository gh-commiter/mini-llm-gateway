package main

// minigw serve: majhen router Mini Gateway za Windows in Linux (kot RouterCore/Server.swift in Router.swift).
// Le šifra MGW2 (AES-GCM, v standardni knjižnici Go), ponudnik claude -p (serve_cli.go) in sinhronizirana kopija
// mape odjemalca (serve_sync.go) in prehodi (serve_gateway.go). Navaden HTTP le z loopback. Brez Siri in Apple FM.

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"maps"
	"minigw/core"
	"minigw/coreapi"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type serveDevice struct {
	ID   string `json:"id"` // javni ključ naprave (Ed25519, base64url), iz dokaza Noise
	Name string `json:"name"`
}

type serveConfig struct {
	RemoteSettings remoteSettingsConfig `json:"remoteSettings,omitempty"`

	Token          string        `json:"token"`
	Key            string        `json:"key"` // zasebni ključ routerja (X25519, base64url); javni del gre v žeton
	Port           int           `json:"port"`
	Address        string        `json:"address,omitempty"` // naslov za poslušanje; prazno = vsi
	Scratch        string        `json:"scratch,omitempty"` // kopije map in pogovori; prazno = mapa predpomnilnika
	Log            string        `json:"log,omitempty"`     // prazno = stderr
	Claude         string        `json:"claude,omitempty"`  // pot do claude; prazno = PATH
	Tools          string        `json:"tools"`             // orodja agenta (--tools, --allowedTools)
	PermissionMode string        `json:"permissionMode"`
	Devices        []serveDevice `json:"devices"`
	AllowAnyDevice bool          `json:"allowAnyDevice,omitempty"` // le pri praznem seznamu: vsaka naprava z žetonom
	AllowLocalApps *bool         `json:"allowLocalApps,omitempty"` // modeli brez žetona za aplikacije tega uporabnika (nil = ne; H1)
	// Bash v tools na Windows teče brez sandboxa (dostop do vsega, kar sme uporabnik): le z izrecnim dovoljenjem.
	AllowUnsandboxedBash bool `json:"allowUnsandboxedBash,omitempty"`
	// 0.6.0 (#106): agents without a sandbox can read the core database (the notes of all projects); the core opens
	// on such a gateway only with this, set by the owner (serve_core_sandbox.go).
	AcceptAgentsReadNotes bool           `json:"acceptAgentsCanReadNotes,omitempty"`
	Gateways              []serveGateway `json:"gateways,omitempty"` // ključi v shrambi sistema, ne tu (serve_gateway.go)
	// Kot nastavitve na Macu (docs/windows-parity.md).
	AllowedClients   string        `json:"allowedClients,omitempty"`   // IP naslovi, ločeni z vejico ali presledkom; prazno = vsi
	AllowPlainRemote bool          `json:"allowPlainRemote,omitempty"` // navaden HTTP z drugih računalnikov (brez ključa naprave)
	ClaudeDisabled   bool          `json:"claudeDisabled,omitempty"`   // Claude CLI izklopljen (privzeto vklopljen)
	AllowedFolders   []string      `json:"allowedFolders,omitempty"`   // dodatne mape, v katerih agenti smejo delati
	AllowLocalTools  bool          `json:"allowLocalTools,omitempty"`  // vsa orodja Claude Code (razen DisabledTools)
	ClaudeAskOthers  bool          `json:"claudeAskOthers,omitempty"`  // agent Claude CLI sme vprašati druge modele
	ClaudeWork       string        `json:"claudeWork,omitempty"`       // #45: najvišji način za pisanje Claude CLI; "" = direct
	DisabledTools    []string      `json:"disabledTools,omitempty"`
	SettingSources   string        `json:"settingSources,omitempty"` // --setting-sources; prazno = brez (hooki iz mape ne tečejo); #67 L6: »project« sme nastaviti tudi env agenta
	Codex            agentCLI      `json:"codex"`                    // Codex CLI (serve_agents.go), privzeto izklopljen
	Grok             agentCLI      `json:"grok"`                     // Grok CLI, privzeto izklopljen
	Foundry          foundryConfig `json:"foundry"`                  // Foundry Local na napravi (foundry.go), privzeto izklopljen
	Copilot          agentCLI      `json:"copilot"`                  // GitHub Copilot CLI, privzeto izklopljen (le branje)
	// #68 (odločitev 7): omrežje gradenj Claude CLI v načinu worktree, kot »Network for builds« na Macu; nil = vklopljeno.
	WorktreeNetwork *bool `json:"worktreeNetwork,omitempty"`

	// M2: real path and identity of each allowed folder, recorded when it is added (or at the first start of a version that
	// has records). A start compares and refuses a folder that differs; it never rewrites a record.
	AllowedRecords map[string]folderRecord `json:"allowedRecords,omitempty"`
	flagFolder     string                  // #96: the folder given only by the deprecated --folder flag (written to the file once, with its record)

	// N4: trajni ID te namestitve prehoda (datoteka lastnika v Scratch; ensureInstance)
	Instance string `json:"instance,omitempty"`

	// 0.6.0 (review A7): devices removed from the list whose core epoch bump is not done yet (offline removal, core
	// unavailable, failed write). Written in the same update that removes the device; cleared after the bump; the
	// next core open does the bump before the project routes are enabled.
	PendingRevocations []string `json:"pendingRevocations,omitempty"`

	// 0.6.0 (review A4): the Claude quota probe (`claude -p /usage`) is off unless the owner turns it on.
	ClaudeQuotaProbe bool `json:"claudeQuotaProbe,omitempty"`

	// #125: names of the gateway's environment variables that agents get besides the base list (agentenv.go); the denylist still applies.
	AgentEnv []string `json:"agentEnv,omitempty"`
}

// folderRecord: the final path and identity of an allowed folder: a stable volume id (Linux statfs f_fsid, Windows volume
// serial; never st_dev, which changes with the mount order) and the inode / file ID (see recordIDOf).
// Ino is 0 for a folder that did not exist when it was recorded (adopted at its first use). Vol 0 = no stable volume
// id (some network/FUSE/tmpfs filesystems, macOS): the inode alone is compared.
type folderRecord struct {
	Real string `json:"real"`
	Vol  uint64 `json:"vol,omitempty"`
	Ino  uint64 `json:"ino,omitempty"`
}

// worktreeNet: »Network for builds« (privzeto vklopljeno, kot na Macu).
func (c serveConfig) worktreeNet() bool { return c.WorktreeNetwork == nil || *c.WorktreeNetwork }

const serveHelp = `minigw serve: Mini Gateway, the LLM gateway, on this computer (Windows, Linux) for minigw clients.

  minigw serve init [--port N] [--config FILE]   create the config, print the minigw connect line
  minigw serve install | uninstall [--config FILE]              start the gateway at sign-in (per user, no admin)
  minigw serve [--port N] [--config FILE]        run the gateway
  minigw serve healthcheck [--port N]            exit 0 when the running gateway answers on loopback (Docker HEALTHCHECK)
  minigw gw status|devices|provider|claude|token …              show or change the gateway, live if it runs
  minigw serve allow|deny|devices|provider|status …             the same as minigw gw devices allow|deny, …

Clients use: MINIGW_WORK=sync, worktree (a git repository, results as branches) or auto minigw … (folder mounts,
native mode and minigw run are macOS only).
Unknown devices are refused; the log prints their ID. Before minigw serve allow, compare the ID with the one on the
client (it is the device key of the computer that just connected): anyone with the token can try to connect.
Connections from this computer itself (loopback) skip the device check and encryption: do not forward the port to
loopback (ssh -L, netsh portproxy, a reverse proxy), or remote clients get the same trust.`

// Privzeta orodja: urejanje datotek v kopiji; Bash (brez sandboxa na Windows) le, če ga nastavitve dodajo.
const defaultTools = "Read,Grep,Glob,Edit,Write,MultiEdit"

func defaultServeConfigPath() string {
	if containerMode() { // so `docker compose exec minigw minigw gw …` finds the gateway's config
		return containerConfig
	}
	dir, err := configBase()
	if err != nil {
		dir = "."
	}
	return filepath.Join(dir, "minigw", "serve.json")
}

// configBase: mapa nastavitev brez spremenljivk okolja (XDG_CONFIG_HOME, HOME, APPDATA): proces, ki jih nastavi, ne
// sme minigw router preusmeriti na lažen serve.json. Windows: znana mapa RoamingAppData; drugod domača mapa iz baze
// uporabnikov. Šele če to ne uspe, os.UserConfigDir.
// knownConfigDirFn: testi (runIsolated) jo preusmerijo; znana mapa ne bere okolja.
var knownConfigDirFn = knownConfigDir

func configBase() (string, error) {
	if dir, err := knownConfigDirFn(); err == nil && dir != "" {
		return dir, nil
	}
	return os.UserConfigDir()
}

func loadServeConfig(path string) (serveConfig, error) {
	var c serveConfig
	data, err := os.ReadFile(path)
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(data, &c); err != nil {
		return c, fmt.Errorf("%s: %v", path, err)
	}
	// Starejši »folder« (mapa za agente brez sinhronizacije) postane dovoljena mapa; privzete mape ni več (kot na Macu).
	var old struct {
		Folder string `json:"folder"`
	}
	if json.Unmarshal(data, &old) == nil && old.Folder != "" && !slices.Contains(c.AllowedFolders, old.Folder) {
		c.AllowedFolders = append(c.AllowedFolders, old.Folder)
	}
	if c.Port == 0 {
		c.Port = 8765
	}
	if c.Tools == "" {
		c.Tools = defaultTools
	}
	if c.PermissionMode == "" {
		c.PermissionMode = "dontAsk"
	}
	ensureBuiltinGateways(&c)
	return c, nil
}

func saveServeConfig(path string, c serveConfig) {
	if err := writeServeConfig(path, c); err != nil {
		fail(err.Error())
	}
}

// lockServeConfig (A5): exclusive interprocess lock (<serve.json>.lock) around a load-modify-write of serve.json, so a
// second process (minigw serve ... without a running gateway, a starting gateway) cannot overwrite it with an older
// snapshot. Waits up to 5 s; if the lock cannot be had (no flock, a foreign file), it goes on unlocked as before.
// Not reentrant: take it once per read-modify-write.
func lockServeConfig(path string) func() {
	f, err := openLockFile(path + ".lock")
	if err != nil {
		return func() {}
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		busy, lerr := tryLockFile(f, true)
		if lerr == nil {
			return func() { unlockFile(f); f.Close() }
		}
		if !busy || time.Now().After(deadline) {
			f.Close()
			return func() {}
		}
	}
}

func writeServeConfig(path string, c serveConfig) error {
	data, _ := json.MarshalIndent(c, "", "  ")
	if err := writeFileAtomic(path, append(data, '\n')); err != nil {
		return errors.New("cannot save " + path + ": " + err.Error())
	}
	return nil
}

// writeFileAtomic: nova datoteka 0600 v isti mapi, Sync, preimenovanje: povezava na poti se ne sledi, datoteka ni
// nikoli širša od 0600 in nikoli napol zapisana.
func writeFileAtomic(path string, data []byte) error {
	os.MkdirAll(filepath.Dir(path), 0o700)
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // po uspešnem preimenovanju ne obstaja več
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := renameReplace(f.Name(), path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(path)); err == nil { // L5: preimenovanje trajno (po najboljših močeh)
		d.Sync()
		d.Close()
	}
	return nil
}

// connectLine: vrstica za odjemalce (žeton#javni ključ routerja).
func connectLine(c serveConfig) string {
	t := connectToken(c)
	if t == "" {
		return ""
	}
	return fmt.Sprintf("minigw connect %s:%d --token '%s'", localIP(), c.Port, t)
}

// connectToken: žeton#javni ključ, kar kopira Copy Token (kot na Macu).
func connectToken(c serveConfig) string {
	k, err := c.privateKey()
	if err != nil {
		return ""
	}
	return c.Token + "#" + base64url(k.PublicKey().Bytes())
}

func (c serveConfig) privateKey() (*ecdh.PrivateKey, error) {
	b, err := fromBase64url(c.Key)
	if err != nil {
		return nil, err
	}
	return ecdh.X25519().NewPrivateKey(b)
}

// scratch: podmapa scratch (c.Scratch nastavi newServer).
func (c serveConfig) scratch(sub string) string {
	p := filepath.Join(c.Scratch, sub)
	os.MkdirAll(p, 0o700)
	return p
}

// clientAllowed: IP na seznamu dovoljenih odjemalcev (prazen seznam = vsi), kot allowedClients na Macu.
func (c serveConfig) clientAllowed(ip string) bool {
	list := strings.FieldsFunc(c.AllowedClients, func(r rune) bool { return r == ',' || r == ' ' })
	if len(list) == 0 {
		return true
	}
	p := net.ParseIP(ip)
	for _, a := range list {
		if q := net.ParseIP(a); q != nil && p != nil && q.Equal(p) {
			return true
		}
	}
	return false
}

// deviceAllowed: naprava s seznama; neznana le pri praznem seznamu z allowAnyDevice. Loopback (ta računalnik) vedno.
func (c serveConfig) deviceAllowed(d *serveDevice, loopback bool) bool {
	if loopback {
		return true
	}
	if len(c.Devices) == 0 { // tudi odjemalec brez ključa naprave (kot na Macu)
		return c.AllowAnyDevice
	}
	if d == nil { // oddaljen odjemalec brez ključa naprave pri nepraznem seznamu nikoli
		return false
	}
	for _, a := range c.Devices {
		if d != nil && a.ID == d.ID {
			return true
		}
	}
	return false
}

// listed: naprava je na seznamu dovoljenih.
func (c serveConfig) listed(id string) bool {
	return slices.ContainsFunc(c.Devices, func(x serveDevice) bool { return x.ID == id })
}

func serveCommand(args []string) {
	sub := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	switch sub { // starejši ukazi: ista koda kot minigw router
	case "allow", "deny":
		routerCommand(append([]string{"devices", sub}, args...), os.Stdin)
		return
	case "devices", "provider", "gateway", "status":
		routerCommand(append([]string{sub}, args...), os.Stdin)
		return
	}
	fs := flag.NewFlagSet("minigw serve", flag.ExitOnError)
	cfgPath := fs.String("config", defaultServeConfigPath(), "config file")
	port := fs.Int("port", 0, "port (default 8765)")
	folder := fs.String("folder", "", "deprecated: adds an allowed folder (use minigw gw claude --folders)")
	fs.BoolVar(&allowDowngrade, "allow-downgrade", false, "install: replace a newer installed minigw (#25)")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, serveHelp) }
	fs.Parse(args)

	switch sub {
	case "healthcheck":
		p := *port
		if p == 0 {
			p = 8765
			if c, err := loadServeConfig(*cfgPath); err == nil {
				p = c.Port
			}
		}
		if err := healthcheck(p, 3*time.Second); err != nil {
			fail("unhealthy: " + err.Error())
		}
		return
	case "init":
		if containerMode() {
			created, err := containerInit(*cfgPath, *port)
			if err != nil {
				fail(err.Error())
			}
			say("Config: " + *cfgPath + map[bool]string{true: " (created)", false: " (kept)"}[created])
			say("The connect line for clients: minigw gw token")
			return
		}
		abs, _ := filepath.Abs(filepath.Dir(*cfgPath)) // zasebna mapa pred prvim zapisom žetona in ključa
		os.MkdirAll(abs, 0o700)
		if err := protectConfigDir(abs); errors.Is(err, errForeignOwner) {
			fail(abs + " " + err.Error() + ": use a folder of your own")
		} else if err != nil {
			say("WARNING: cannot make " + abs + " private to this user: use the default config folder")
		}
		defer lockServeConfig(*cfgPath)() // B3: load-modify-write, after the directory ownership check
		c, err := loadServeConfig(*cfgPath)
		created := errors.Is(err, os.ErrNotExist)
		if created {
			c = newServeConfig()
		} else if err != nil {
			fail(err.Error())
		}
		if *port != 0 {
			c.Port = *port
		}
		deprecatedFolder(&c, *folder)
		saveServeConfig(*cfgPath, c)

		if connectLine(c) == "" {
			fail("invalid key in " + *cfgPath)
		}
		say("Config: " + *cfgPath)
		if !created { // žeton le ob prvem init (ponovni install.sh --gateway ga ne izpiše v loge)
			say("Config kept. The connect line for clients: minigw gw token")
			return
		}
		say("On each client run:")
		say("  " + connectLine(c))
		say("Then start the gateway with: minigw serve" + map[bool]string{true: "", false: " --config " + *cfgPath}[*cfgPath == defaultServeConfigPath()])
		say("Unknown devices are refused; the gateway log shows how to allow one (minigw serve allow <id>).")
		return
	case "install", "uninstall":
		msg, err := serviceCommand(sub, runtime.GOOS, *cfgPath)
		if err != nil {
			fail(err.Error())
		}
		say(msg)
		return
	case "":
	case "help":
		say(serveHelp)
		return
	default:
		fail("unknown command minigw serve " + sub + "\n\n" + serveHelp)
	}

	initReaper()         // #52: kot PID 1 (vsebnik brez --init) prehod teče v otroku, ta proces le žanje
	if containerMode() { // the entrypoint is `minigw serve`: first start creates the config, later starts keep it
		if _, err := containerInit(*cfgPath, *port); err != nil {
			fail(err.Error())
		}
	}
	c, err := loadServeConfig(*cfgPath)
	if errors.Is(err, os.ErrNotExist) {
		fail("cannot read " + *cfgPath + ": run minigw serve init first (" + err.Error() + ")")
	} else if err != nil {
		fail("the gateway cannot start with these settings, fix them: " + err.Error())
	}
	if *port != 0 {
		c.Port = *port
	}
	deprecatedFolder(&c, *folder)
	if err := ensureInstance(*cfgPath, &c); err != nil {
		fail(err.Error())
	}
	s, err := newServer(c, *cfgPath)
	if err != nil {
		fail(err.Error())
	}
	s.openCore()
	hardenRouter() // Linux: ni dumpable (agenti ne berejo pomnilnika routerja)
	// #81 L1, N2: žeton Copilot do 0.5.24 se ne uporablja več; izbriše se le, če je, v ozadju (zaklenjena shramba
	// ključev ne ustavi zagona). ponytail: visi secret-tool ostane do konca procesa; rok, če bo to kdaj težava.
	go func() {
		if t, _ := keyGet(s.cfgDir, agentLoginKey("copilot")); t != "" {
			keyDel(s.cfgDir, agentLoginKey("copilot"))
		}
	}()
	ln, err := listenRouter(c)
	if err != nil {
		fail(err.Error())
	}
	s.announce(ln)
	if !s.scratchOther.Load() { // N4: v mapi drugega prehoda nič (tudi ne čiščenje gitexec in mxc)
		go removeLeftoverCopies(s.conf().scratch("sync"), "") // #104: a removal that crashed between rename and delete
		sandboxInit(s.conf().Scratch, s.cfgDir, s.log.Printf) // #68: Windows, preizkus škatle MXC pred strežbo
	}
	fail(s.serve(ln).Error())
}

// listenRouter: na Windows z SO_EXCLUSIVEADDRUSE (listenControl), da drug proces ne prevzame vrat.
func listenRouter(c serveConfig) (net.Listener, error) {
	return (&net.ListenConfig{Control: listenControl}).Listen(context.Background(), "tcp", net.JoinHostPort(c.Address, strconv.Itoa(c.Port)))
}

// newServeConfig: nov žeton in ključ routerja (serve init, prvi zagon pladnja).
func newServeConfig() serveConfig {
	k, _ := ecdh.X25519().GenerateKey(rand.Reader)
	t := make([]byte, 24)
	rand.Read(t)
	c := serveConfig{Token: "mgw-" + base64url(t), Key: base64url(k.Bytes()), Port: 8765, Tools: defaultTools,
		PermissionMode: "dontAsk", Devices: []serveDevice{}, Instance: newInstanceID()}
	if base := newScratchDefault(); base != "" { // N4, odločitev 3: <osnova>\<instanca>
		c.Scratch = filepath.Join(base, c.Instance)
	}
	return c
}

// newScratchDefault (#68, odločitev lastnika; N4, odločitev 3): privzeta OSNOVA za Scratch (mapa prehoda je
// <osnova>\<instanca>). Windows: zunaj domače mape (škatla MXC sicer pokaže imena v njej): prvi fiksni pogon, ki ni
// sistemski, sicer sistemski, mapa minigw-scratch (protectScratch ji da DACL scratchParentSDDL). Drugod
// <predpomnilnik>/minigw-scratch. Obstoječe namestitve (0.5.23 <osnova>\<uporabnik>, prazno = defaultScratch) ostanejo.
func newScratchDefault() string {
	if runtime.GOOS != "windows" {
		if dir, err := os.UserCacheDir(); err == nil {
			return filepath.Join(dir, "minigw-scratch")
		}
		return ""
	}
	drives, system := fixedDrives()
	return pickScratch(drives, system)
}

// pickScratch: <prvi fiksni ne-sistemski pogon>\minigw-scratch, sicer <sistemski>\minigw-scratch.
func pickScratch(drives []string, system string) string {
	root := system
	for _, d := range drives {
		if !strings.EqualFold(d, system) {
			root = d
			break
		}
	}
	if root == "" {
		root = "C:"
	}
	return strings.TrimRight(root, `\`) + `\minigw-scratch`
}

// announce: vrstica zagona, opozorila o ključih prehodov in odkrivanje modelov v ozadju.
func (s *server) announce(ln net.Listener) {
	c := s.conf()
	off := ""
	if r := s.claudeInfo().Off; r != "" {
		off = " (Claude CLI and Codex off: " + r + ")"
	}
	agents := ""
	for _, k := range []agentKind{codexKind, grokKind, copilotKind} {
		if p, _ := resolveAgent(k, k.conf(c).Executable); p != "" {
			agents += fmt.Sprintf(" %s=%q", k.name, p)
		}
	}
	s.log.Printf("minigw %s serving on %s (MGW2), claude=%q%s folders=%q%s scratch=%q devices=%d providers=%d config=%q pid=%d", version, ln.Addr(),
		strings.Join(s.claudeExe(), " "), agents, strings.Join(c.AllowedFolders, ","), off, c.Scratch, len(c.Devices), len(c.Gateways), s.cfgPath, os.Getpid())
	logBwrapMode(s.cfgDir, s.log.Printf)
	for _, g := range c.Gateways {
		if key, where := keyGet(s.cfgDir, g.Name); key == "" && !g.Disabled { // izklopljen (npr. vgrajen brez ključa): brez opozorila
			s.log.Printf("WARNING: provider %s has no API key: run minigw gw provider add %s %s", g.Name, g.Name, g.BaseURL)
		} else if strings.HasSuffix(where, ".json") && runtime.GOOS == "linux" {
			s.log.Printf("WARNING: gateway %s: no Secret Service (secret-tool), the API key is in %s (mode 0600)", g.Name, where)
		}
	}
	go s.modelList() // odkrivanje modelov prehodov v ozadju
}

// validDeviceID: ID, kot ga izpiše zavrnitev (base64url 32 bajtov javnega ključa, 43 znakov).
func validDeviceID(id string) bool {
	b, err := fromBase64url(id)
	return err == nil && len(b) == 32 && base64url(b) == id
}

// localIP: prvi naslov IPv4, ki ni loopback (za vrstico minigw connect).
func localIP() string {
	addrs, _ := net.InterfaceAddrs()
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && !n.IP.IsLoopback() && n.IP.To4() != nil {
			return n.IP.String()
		}
	}
	return "<this-computer>"
}

type server struct {
	mu      sync.RWMutex // cfg, claude, pending: spremembe prek skrbniškega API med delovanjem
	cfg     serveConfig
	cfgPath string
	cfgDir  string      // mapa nastavitev (žeton, ključ routerja): agentu prepovedana
	claude  []string    // claude.exe ali node + cli.js; prazno = ni nameščen
	pending []apiDevice // nedavno zavrnjene naprave (največ 20)
	state   *gwState    // zadnji stik in priklopi naprav, seje (state.json; serve_history.go)
	admin   string      // skrivnost skrbniškega API (admin.secret)
	offline bool        // minigw router brez tekočega routerja: le serve.json
	// offReason: zakaj sta Claude CLI in Codex ob zagonu izklopljena (H1: dovoljena mapa s Scratch); dnevnik, status, stran.
	offReason  string
	offFolders []string // dovoljene mape iz serve.json, izpuščene ob zagonu (stran jih pokaže, da jih uporabnik odstrani)
	// offUnchecked, offErrors: med offFolders tiste, ki jih ni mogoče preveriti, in napake razrešitve (stran sestavi razlog)
	offUnchecked, offErrors []string
	wasMissing              sync.Map // #83: dovoljene mape, ki so kdaj manjkale (agentFolders); odide le z mapo s seznama
	refusedLogged           sync.Map // mapa → *folderRefusals (razlogi, ki so že v dnevniku; omejeno)
	startRefused            sync.Map // M2: mapa → razlog; mapa se je od zapisa spremenila, ko je prehod bil ustavljen
	runRefused              sync.Map // A1, A7: mapa → razlog; zavrnjena ob zadnjem zagonu agenta (prava pot, istovetnost)
	settings                settingsState
	remoteAuth              *remoteAuth
	pick                    atomic.Pointer[pickFunc] // izbirno okno pladnja (Windows); nil = ni GUI
	picking                 atomic.Bool              // eno okno naenkrat
	// agentsRunning: tekoči procesi agentov (claude, codex, grok), za status in posodobitev brez prekinitve
	agentsRunning atomic.Int32
	scratchGate   sync.RWMutex // zahteve odjemalcev bralno, premik Scratch pisalno (serve_scratchmove.go)
	scratchOther  atomic.Bool  // N4: Scratch je mapa drugega prehoda: brez agentov in čiščenja (serve_scratchowner.go)
	foundry       foundryState // Foundry Local: vrata, modeli
	labels        labelState
	key           *ecdh.PrivateKey
	log           *log.Logger
	hub           *shareHub
	sessions      sessionRegistry
	procs         chan struct{} // največ hkratnih procesov claude
	tmpMu         sync.Mutex
	tmpRoot       string        // tempRoot: koren kratkih map TMPDIR tekov Claude CLI v worktree
	tmpRoots      []string      // #56: vsi koreni, ki jih je ta proces naredil (denyRead in skriti pod bwrap)
	gwSlots       chan struct{} // največ hkratnih zahtev k prehodom
	gateways      gwCatalog
	limitsMu      sync.Mutex
	limits        map[string]limitHit // limitKey → limitHit: napaka agenta za ponovitev brez pretoka (noteFinal), največ maxLimitHits
	activity      activityLog         // tekoče in zadnje zahteve modelom (GET /activity)
	core          *core.Store         // 0.6.0 core (serve_core.go); nil = not opened (offline) or unusable (coreErr)
	coreErr       error
	autoStop      chan struct{} // the automatic upstream push (serve_upstream_auto.go): closed to stop it
	autoDone      chan struct{}
	autoTick      atomic.Int64               // ns between looks for a due link (0: ten seconds); a test shortens it
	coreStale     string                     // the core folder of an earlier period that still holds data while the core is refused (serve_core_sandbox.go)
	coreHook      func(r *req, point string) // tests: pause a member operation after admission
	api           *coreapi.API               // the core's request handler (serve_core.go); the usage recorder runs in it once openCore started it
	quota         quotaState                 // quota and provider credit (serve_quota.go)
}

func newServer(c serveConfig, cfgPath string) (*server, error) {
	if _, err := c.RemoteSettings.tlsConfig(cfgPath); err != nil {
		return nil, err
	}
	var remote *remoteAuth
	var remoteErr error
	if c.RemoteSettings.Enabled {
		var err error
		remote, err = newRemoteAuth(cfgPath, nil)
		if err != nil { // fail closed for remote login only; the gateway itself keeps running
			remoteErr, remote = err, nil
		}
	}
	k, err := c.privateKey()
	if err != nil || c.Token == "" {
		return nil, errors.New("config needs token and key: run minigw serve init")
	}
	cfgDir, _ := filepath.Abs(filepath.Dir(cfgPath))
	ensureBuiltinGateways(&c)
	containerOff := containerForce(&c)
	if c.Scratch == "" {
		if c.Scratch = defaultScratch(); c.Scratch == "" {
			return nil, errors.New("no cache folder for copies: set \"scratch\" in the config")
		}
	}
	if c.Scratch, err = filepath.Abs(c.Scratch); err != nil || under(c.Scratch, cfgDir) {
		return nil, errors.New("scratch folder: must not be inside the config folder " + cfgDir)
	}
	if err := protectScratch(c.Scratch); errors.Is(err, errScratchTaken) { // L1′
		return nil, fmt.Errorf("scratch folder %s: %v: set \"scratch\" in %s to a folder of your own (another user on this PC uses %s)",
			c.Scratch, err, cfgPath, c.Scratch)
	} else if errors.Is(err, errForeignOwner) || errors.Is(err, errUnprotected) || errors.Is(err, errScratchLink) || errors.Is(err, errScratchNetwork) {
		return nil, fmt.Errorf("scratch folder %s: %v: set \"scratch\" in %s to a folder of your own", c.Scratch, err, cfgPath)
	} else if err != nil {
		return nil, fmt.Errorf("scratch folder %s: %v: use a folder of your own", c.Scratch, err)
	}
	for i, g := range c.Gateways { // ročno urejen serve.json: ista pravila kot gateway add
		if !validGatewayName.MatchString(g.Name) {
			return nil, fmt.Errorf("provider name %q in the config: letters, digits, . _ - (up to 32)", g.Name)
		}
		if c.Gateways[i].BaseURL, err = checkGatewayURL(g.BaseURL, g.Insecure); err != nil {
			return nil, fmt.Errorf("provider %s in the config: %v", g.Name, err)
		}
	}
	protectErr := protectConfigDir(cfgDir)
	if errors.Is(protectErr, errForeignOwner) {
		return nil, fmt.Errorf("the config folder %s %v: use a folder of your own", cfgDir, protectErr)
	}
	if !validAddress(c.Address) {
		return nil, errors.New("address " + c.Address + ": use empty (all), 0.0.0.0, :: or 127.0.0.1, so that minigw gw and the admin API reach the gateway on 127.0.0.1; limit clients with a firewall")
	}
	// H1: dovoljena mapa, ki vsebuje Scratch (ali je v njem), bi agentom pokazala zrcala in kopije drugih naprav:
	// ob zagonu (ročno urejen serve.json) take mape ne veljajo, Claude CLI in Codex sta izklopljena, opozorilo v dnevniku.
	var offReason string
	var unchecked, offErrors []string // izpuščene mape, ki jih ni mogoče preveriti; napake razrešitve (stran)
	bad := append(scratchOverlaps(c.AllowedFolders, c.Scratch), copilotCacheOverlaps(c.AllowedFolders)...)
	slices.Sort(bad)
	if bad = slices.Compact(bad); len(bad) > 0 { // mapa je lahko v obeh
		var unresolved []string // #83: nerazrešljiva mapa (dostop zavrnjen, NAS brez povezave) šteje kot prekrivanje
		for i, f := range append([]string{c.Scratch, copilotCacheDir()}, bad...) {
			if _, err := realPath(f); err != nil {
				unresolved = append(unresolved, err.Error())
				if i < 2 { // Scratch ali predpomnilnik: nobene mape ni mogoče preveriti
					unchecked = bad
				} else if !slices.Contains(unchecked, f) {
					unchecked = append(unchecked, f)
				}
			}
		}
		offErrors = unresolved
		why := " contain or are inside the scratch folder " + c.Scratch + " or Copilot's package cache " + copilotCacheDir()
		if len(unresolved) > 0 {
			why += ", or cannot be checked (" + strings.Join(unresolved, "; ") + ")"
		}
		offReason = "the allowed folder(s) " + strings.Join(bad, ", ") + why + ": they are left out; save the allowed folders without them (settings page → Claude CLI → Allowed folders, or minigw gw claude --folders …), then turn Claude CLI and Codex on"
		c.AllowedFolders = slices.DeleteFunc(slices.Clone(c.AllowedFolders), func(f string) bool { return slices.Contains(bad, f) })
		c.ClaudeDisabled, c.Codex.Enabled = true, false
	}
	var missing []string // #83: manjka ob zagonu (odklopljen pogon): ostane, agentFolders jo preveri strožje (wasMissing)
	for _, f := range c.AllowedFolders {
		if _, err := os.Lstat(f); errors.Is(err, os.ErrNotExist) {
			missing = append(missing, f)
		}
	}
	had := c.AllowedRecords
	exe, err := checkAgent(&c, cfgDir, slices.Clone(c.AllowedFolders)) // M2: saved folders keep their names and records
	if err != nil {
		return nil, err
	}
	secret, err := adminSecret(cfgDir)
	if err != nil {
		return nil, err
	}
	out := logOut
	if c.Log != "" {
		f, err := os.OpenFile(c.Log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		out = f
	}
	secretsFor(cfgDir) // the place of the secrets is chosen here, once, and never changes while this process runs
	s := &server{cfg: c, cfgPath: cfgPath, cfgDir: cfgDir, claude: exe, admin: secret, key: k, log: log.New(out, "", log.LstdFlags), hub: newShareHub(),
		sessions: sessionRegistry{m: map[string]string{}}, procs: make(chan struct{}, 6),
		gwSlots: make(chan struct{}, 16), state: loadState(filepath.Join(cfgDir, "state.json"))}
	s.remoteAuth = remote
	s.log.Printf("secrets: %s", secretsFor(cfgDir).Where())
	if remoteErr != nil {
		s.log.Printf("WARNING: remote settings are off: %v (fix or remove %s, then restart)", remoteErr, filepath.Join(cfgDir, "remote-settings.lockouts.json"))
	}
	s.api = s.newAPI()
	cleanStaleTempRoots(tempBase())
	s.state.prune(c.Devices)
	switch {
	case runtime.GOOS == "windows" && len(unsandboxedTools(c.Tools)) > 0:
		s.log.Printf("WARNING: %s allowed without a sandbox: agents can run any command as this user and read the provider API keys in Credential Manager and the admin secret",
			strings.Join(unsandboxedTools(c.Tools), ", "))
	case runtime.GOOS == "windows" || !hasBash(c.Tools):
	default:
		s.log.Printf("WARNING: Bash is allowed; it runs only in Claude Code's sandbox (on Linux it needs bubblewrap and socat)")
	}
	if containerOff {
		s.log.Print("WARNING: " + containerRefusal + "; the agents in the config were turned off")
	}
	s.hub.logf = s.log.Printf
	s.hub.nestedBlocker = s.nestedBlocker
	if s.offReason = offReason; offReason != "" {
		s.offFolders, s.offUnchecked, s.offErrors = bad, unchecked, offErrors
		s.log.Print("WARNING: Claude CLI and Codex are off: " + offReason)
	}
	if protectErr != nil {
		s.log.Printf("WARNING: cannot make %s private to this user (%v): other users of this computer may read the token, the gateway key and the admin secret; use the default config folder", cfgDir, protectErr)
	}
	if len(exe) == 0 {
		s.log.Printf("WARNING: claude not found (install Claude Code or set \"claude\" in the config); no models")
	}
	if s.cfg.Instance == "" { // le testi (zagon ga shrani prej, ensureInstance)
		s.cfg.Instance = newInstanceID()
	}
	for _, f := range missing {
		s.wasMissing.Store(f, true)
	}
	s.checkFolderRecords(had, missing)
	s.claimScratch()
	return s, nil
}

// checkFolderRecords (M2): at start, a saved folder that exists and differs from its record (real path or identity) is
// refused like a changed folder at run time; a folder without a record (an old config) is recorded once and saved.
// Nothing here rewrites a name or an existing record.
func (s *server) checkFolderRecords(had map[string]folderRecord, missing []string) {
	var added []string
	for _, f := range s.cfg.AllowedFolders {
		rec, ok := had[f]
		if !ok {
			added = append(added, f)
			s.log.Printf("recorded %s -> %s", f, s.cfg.AllowedRecords[f].Real)
			continue
		}
		if slices.Contains(missing, f) {
			continue
		}
		r, err := realPath(f)
		if err != nil {
			continue // the run-time check refuses it
		}
		why := ""
		if !samePath(r, rec.Real) {
			why = "its real path changed to " + r
		} else if id, err := recordIDOf(r); err == nil && !rec.matches(id) {
			why = "its identity changed (another folder is there now)"
		}
		if why != "" {
			s.startRefused.Store(f, why)
			s.logRefusal(f, why)
		}
	}
	if len(added) > 0 {
		if err := saveFolderRecords(s.cfgPath, s.cfg.AllowedRecords, added, s.cfg.flagFolder); err != nil {
			s.log.Printf("WARNING: cannot save the folder records (%v): they are recorded again at the next start", err)
		}
	}
	s.checkedAgentFolders(s.cfg, "") // W3: the run-time checks (owner, link) also at start: log and `refused` agree
}

// saveFolderRecords: adds the records of folders that have none in the config file, including a folder given only by
// --folder (nothing else changes).
func saveFolderRecords(path string, records map[string]folderRecord, folders []string, flagFolder string) error {
	defer lockServeConfig(path)() // A5
	file, err := loadServeConfig(path)
	if err != nil {
		return err
	}
	if file.AllowedRecords == nil {
		file.AllowedRecords = map[string]folderRecord{}
	}
	changed := false
	for _, f := range folders {
		if _, ok := file.AllowedRecords[f]; !ok {
			if !slices.Contains(file.AllowedFolders, f) {
				if f != flagFolder { // a folder removed from the file meanwhile stays removed; only the --folder one is written (#96)
					continue
				}
				file.AllowedFolders = append(file.AllowedFolders, f)
			}
			file.AllowedRecords[f], changed = records[f], true
		}
	}
	if !changed {
		return nil
	}
	return writeServeConfig(path, file)
}

// saveFolderIdentity (B2): fills the identity of a record that has none (nothing else changes).
func saveFolderIdentity(path, folder string, id fileID) error {
	defer lockServeConfig(path)()
	file, err := loadServeConfig(path)
	if err != nil {
		return err
	}
	rec, ok := file.AllowedRecords[folder]
	if !ok || rec.Ino != 0 || !slices.Contains(file.AllowedFolders, folder) {
		return nil
	}
	file.AllowedRecords = maps.Clone(file.AllowedRecords)
	rec.Vol, rec.Ino = id.dev, id.ino
	file.AllowedRecords[folder] = rec
	return writeServeConfig(path, file)
}

// logOut: dnevnik routerja brez »log« v nastavitvah; pladenj ga nastavi na svojo datoteko pred newServer, da gredo
// tja tudi opozorila ob zagonu (konzole nima).
var logOut io.Writer = os.Stderr

// defaultScratch: kopije map in pogovori v mapi predpomnilnika uporabnika.
func defaultScratch() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "minigw", "scratch")
}

// deprecatedFolder: zastareli --folder (minigw serve, serve init) doda dovoljeno mapo; skripte delujejo naprej.
func deprecatedFolder(c *serveConfig, f string) {
	if f == "" {
		return
	}
	abs, _ := filepath.Abs(f)
	if !slices.ContainsFunc(c.AllowedFolders, func(existing string) bool {
		return samePath(existing, abs) || sameReal(existing, abs)
	}) {
		c.AllowedFolders = append(c.AllowedFolders, abs)
		c.flagFolder = abs
	}
	say("--folder is deprecated: " + abs + " is now an allowed folder (use --folders)")
}

// checkAgent: mapa ne sme biti blizu mape nastavitev, claude mora obstajati, Bash na Windows le z dovoljenjem.
// Za zagon in za spremembe prek skrbniškega API. kept (#83, M2): že shranjene mape (ob zagonu vse, ob spremembi te, ki
// so že na seznamu): smejo manjkati, da odklopljen pogon ne ustavi prehoda, ostanejo zapisane, kot so (ne cilj
// povezave), in obdržijo svoj zapis (AllowedRecords); nova mapa, ki je ni, je zavrnjena, in dobi nov zapis.
func checkAgent(c *serveConfig, cfgDir string, kept []string) ([]string, error) {
	records := make(map[string]folderRecord, len(c.AllowedFolders))
	for i, f := range c.AllowedFolders {
		if f == "" || !filepath.IsAbs(f) {
			return nil, errors.New("allowed folder must be an absolute path: " + f)
		}
		real, err := checkFolder(f, cfgDir, slices.Contains(kept, f))
		if err != nil {
			return nil, err
		}
		if !slices.Contains(kept, f) { // a saved folder keeps its name and its record (M2)
			c.AllowedFolders[i] = real
		}
		f = c.AllowedFolders[i]
		if old, ok := c.AllowedRecords[f]; ok && slices.Contains(kept, f) {
			records[f] = old
			continue
		}
		r, err := realPath(f) // a new folder, or an old config without records: record the current state
		if err != nil {
			return nil, err
		}
		rec := folderRecord{Real: r}
		if id, err := recordIDOf(r); err == nil {
			rec.Vol, rec.Ino = id.dev, id.ino
		}
		records[f] = rec
	}
	c.AllowedRecords = records
	if bad := scratchOverlaps(c.AllowedFolders, c.Scratch); len(bad) > 0 { // H1: PATCH, minigw gw claude --folders, serve.json
		return nil, errors.New("allowed folder " + bad[0] + " contains or is inside the scratch folder " + c.Scratch +
			", or cannot be checked (agents could change the gateway's mirrors and other devices' copies): choose another folder")
	}
	if bad := copilotCacheOverlaps(c.AllowedFolders); len(bad) > 0 { // #26
		return nil, errors.New("allowed folder " + bad[0] + " contains or is inside Copilot's package cache " + copilotCacheDir() +
			" (agents could plant code the gateway runs): choose another folder")
	}
	for _, t := range c.DisabledTools {
		if !validTools.MatchString(t) {
			return nil, errors.New("disabled tool: not a tool name: " + t)
		}
	}
	if !validSources.MatchString(c.SettingSources) {
		return nil, errors.New("setting sources: comma-separated user, project, local (or empty)")
	}
	if c.PermissionMode == "" {
		c.PermissionMode = "dontAsk"
	}
	if !slices.Contains([]string{"dontAsk", "acceptEdits", "auto", "plan"}, c.PermissionMode) {
		return nil, errors.New("permission mode: dontAsk, acceptEdits, auto or plan")
	}
	exe, err := resolveClaude(c.Claude)
	if err != nil {
		return nil, err
	}
	return exe, nil
}

// unsandboxedRefusal (#68): na Windows brez škatle MXC ukazi agenta (lokalna orodja, Bash, PowerShell) le z
// allowUnsandboxedBash. Prej ob nalaganju nastavitev; zdaj ob zahtevi, ker o škatli odloči preizkus ob zagonu.
// "" = dovoljeno.
func (c serveConfig) unsandboxedRefusal(cfgDir string) string {
	if runtime.GOOS != "windows" || c.AllowUnsandboxedBash || agentSandboxed(cfgDir) {
		return ""
	}
	if c.AllowLocalTools {
		return "local tools include commands (Bash, PowerShell), which have no sandbox on Windows: also set \"allowUnsandboxedBash\": true, or turn local tools off"
	}
	if t := unsandboxedTools(c.Tools); len(t) > 0 {
		return "tools " + strings.Join(t, ", ") + " have no sandbox on Windows: remove them from tools, or set \"allowUnsandboxedBash\": true to let agents run any command as this user (and read the provider API keys in Credential Manager and the admin secret)"
	}
	return ""
}

var validSources = regexp.MustCompile(`^((user|project|local)(,(user|project|local))*)?$`)

// checkFolder: mapa obstaja (povezave razrešene) in ni v mapi nastavitev ali okoli nje. missingOK (#83): mapa, ki je
// ni (pogon ni priklopljen), ostane, kot je, preverjena po realPath (najbližja obstoječa nadrejena mapa).
func checkFolder(f, cfgDir string, missingOK bool) (string, error) {
	abs, _ := filepath.Abs(f)
	real, err := filepath.EvalSymlinks(abs)
	if err != nil && runtime.GOOS == "windows" { // stičišče sredi poti (C:\work\x\proj, x = stičišče): EvalSymlinks pade
		if r, ferr := finalPath(abs); ferr == nil {
			real, err = r, nil
			if strings.HasPrefix(r, `\\`) && !strings.HasPrefix(abs, `\\`) {
				real = abs // mapiran pogon: ostane črka (Claude Code ne bere poti UNC); fin spodaj preveri r
			}
		}
	}
	var fin string
	if _, lerr := os.Lstat(abs); err != nil && missingOK && errors.Is(lerr, os.ErrNotExist) {
		if fin, err = realPath(abs); err != nil { // npr. visoča povezava nad njo
			return "", errors.New("folder: " + err.Error())
		}
		real = abs
	} else {
		if err != nil {
			return "", errors.New("folder: " + err.Error())
		}
		if st, err := os.Stat(real); err != nil || !st.IsDir() {
			return "", errors.New("not a folder: " + f)
		}
		// Windows: EvalSymlinks stičišča ne razreši; finalPath ga (preverba; shranjena ostane pot EvalSymlinks).
		if fin, err = finalPath(abs); err != nil {
			return "", errors.New("folder: " + err.Error())
		}
	}
	realCfg, err := filepath.EvalSymlinks(cfgDir)
	if err != nil {
		realCfg = cfgDir
	}
	finCfg, err := finalPath(cfgDir)
	if err != nil { // #83: brez nadomestka
		return "", errors.New("config folder: " + err.Error())
	}
	for _, a := range []string{abs, real, fin} {
		for _, d := range []string{cfgDir, realCfg, finCfg} {
			if under(d, a) || under(a, d) { // agent bi dosegel žeton in ključ routerja
				return "", errors.New("folder must not contain or be inside the config folder " + cfgDir)
			}
		}
	}
	return real, nil
}

// windowsSafeTools: orodja, ki na Windows ne poganjajo ukazov (dostop do datotek omeji Claude Code na ./**).
// Vse drugo (Bash, PowerShell, neznana imena) na Windows zahteva allowUnsandboxedBash.
var windowsSafeTools = map[string]bool{"Read": true, "Grep": true, "Glob": true, "LS": true, "Edit": true, "Write": true,
	"MultiEdit": true, "NotebookEdit": true, "NotebookRead": true, "WebFetch": true, "WebSearch": true, "TodoWrite": true}

func unsandboxedTools(tools string) []string {
	var out []string
	for _, t := range strings.Split(tools, ",") {
		if t = strings.TrimSpace(t); t != "" && !windowsSafeTools[t] {
			out = append(out, t)
		}
	}
	return out
}

var errForeignOwner = errors.New("is owned by another user")

// errScratchNetwork (W5, Windows): na omrežnem disku (preslikan pogon, \\strežnik\mapa) je lastnik map lastnik
// strežnika (NAS: njegov SID), ne ta uporabnik; lastnika in DACL tam ni mogoče preveriti (preverba ostane).
var errScratchNetwork = errors.New("Scratch is not supported on a network share: the owner of folders there cannot be checked")

var errUnprotected = errors.New("is not protected from other users: ask an administrator to protect it")

// errScratchTaken: mapa Scratch sama je drugega uporabnika (ne nadrejena mapa); errScratchLink: povezava, ne prava mapa.
var (
	errScratchTaken = fmt.Errorf("%w", errForeignOwner)
	errScratchLink  = errors.New("is a link (junction or symlink), not a real folder")
)

// scratchACE: vnos DACL (vrsta, zastavice, maska, SID) za scratchParentOK.
type scratchACE struct {
	typ, flags byte
	mask       uint32
	sid        string
}

// scratchParentOK (L1′): skupna nadrejena mapa <pogon>\minigw-scratch (v njej mapa vsakega prehoda) je prava mapa (ne
// junction, symlink ali druga točka ponovne razčlenitve); kdor ni lastnik, Administrators, SYSTEM ali ta uporabnik,
// sme v njej le prehod, seznam in novo podmapo (ne brisati, preimenovati, spreminjati pravic, pisati datotek).
// Naša mapa dobi tak DACL tako ali tako (scratchParentSDDL).
func scratchParentOK(mode os.FileMode, owner, me string, dacl []scratchACE) error {
	if !mode.IsDir() || mode&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return errScratchLink
	}
	if owner == me {
		return nil
	}
	// FILE_LIST_DIRECTORY, ADD_SUBDIRECTORY, READ_EA, TRAVERSE, READ_ATTRIBUTES, READ_CONTROL, SYNCHRONIZE,
	// GENERIC_EXECUTE, GENERIC_READ
	const allowed = 0x1 | 0x4 | 0x8 | 0x20 | 0x80 | 0x20000 | 0x100000 | 0x20000000 | 0x80000000
	for _, a := range dacl {
		trusted := a.sid == owner || a.sid == me || a.sid == "S-1-5-32-544" || a.sid == "S-1-5-18" ||
			a.sid == "S-1-3-0" || a.sid == "S-1-3-4" // CREATOR OWNER, OWNER RIGHTS
		switch {
		case a.flags&0x8 != 0 || trusted: // INHERIT_ONLY_ACE: ne velja za to mapo
		case a.typ == 5 || a.typ == 9 || a.typ == 11: // druge vrste dovolitev: ne razčlenimo
			return errUnprotected
		case a.typ == 0 && a.mask&^allowed != 0:
			return errUnprotected
		}
	}
	return nil
}

// scratchDirOK (L1′): mapa prehoda v minigw-scratch (katerokoli ime) je prava mapa tega uporabnika.
func scratchDirOK(mode os.FileMode, owner, me string) error {
	if !mode.IsDir() || mode&(os.ModeSymlink|os.ModeIrregular) != 0 {
		return errScratchLink
	}
	if owner != me {
		return errScratchTaken
	}
	return nil
}

// protectConfigDir: na Windows mapa nastavitev zunaj %AppData% dobi DACL samo za lastnika (v %AppData% je že
// zasebna). Drugod je mapa 0700.
func protectConfigDir(cfgDir string) error {
	appData, err := configBase()
	if runtime.GOOS != "windows" || (err == nil && under(cfgDir, appData)) {
		return nil
	}
	return protectDir(cfgDir)
}

// validAddress: naslov, na katerem router posluša tudi na 127.0.0.1 (skrbniški API in minigw router ga potrebujeta).
func validAddress(a string) bool {
	return a == "" || a == "0.0.0.0" || a == "::" || a == "127.0.0.1"
}

// conf: posnetek nastavitev; rezine se ne spreminjajo na mestu (update jih kopira).
func (s *server) conf() serveConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c := s.cfg
	containerForce(&c) // container mode: no local agent at execution time, whatever the settings say
	return c
}

func (s *server) claudeExe() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.claude
}

// update: sprememba velja takoj in se shrani. f teče dvakrat (na serve.json in na tekoče nastavitve, ki imajo še
// zastavice ukazne vrstice in privzete vrednosti), zato brez stranskih učinkov.
func (s *server) update(f func(*serveConfig) error, commit ...func()) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer lockServeConfig(s.cfgPath)() // A5: load-modify-write of serve.json, also against other minigw processes
	clone := func(c serveConfig) serveConfig {
		c.RemoteSettings.AllowedSourceCIDRs = slices.Clone(c.RemoteSettings.AllowedSourceCIDRs)
		c.Devices = slices.Clone(c.Devices)
		c.Gateways = slices.Clone(c.Gateways)
		c.PendingRevocations = slices.Clone(c.PendingRevocations)
		for i := range c.Gateways {
			c.Gateways[i].Models = slices.Clone(c.Gateways[i].Models) // nil ostane nil (vsi modeli)
		}
		return c
	}
	live := clone(s.cfg)
	if err := f(&live); err != nil {
		return err
	}
	if remoteTrustChanged(s.cfg.RemoteSettings, live.RemoteSettings) || !s.cfg.RemoteSettings.Enabled && live.RemoteSettings.Enabled {
		return errors.New("remote settings changes require restart")
	}
	if err := containerCheck(live); err != nil {
		return err
	}
	file, err := loadServeConfig(s.cfgPath)
	if err != nil {
		return err
	}
	file = clone(file)
	containerForce(&file)                    // an imported serve.json with agents on: f runs on the forced copy, as on the live one
	for k, v := range s.cfg.AllowedRecords { // R1: a kept folder keeps the live record even if the file has none (failed save at start)
		if _, ok := file.AllowedRecords[k]; !ok && slices.Contains(file.AllowedFolders, k) {
			recs := maps.Clone(file.AllowedRecords)
			if recs == nil {
				recs = map[string]folderRecord{}
			}
			recs[k], file.AllowedRecords = v, recs
		}
	}
	if f(&file) != nil {
		return errors.New("serve.json differs from the running gateway: restart minigw serve")
	}
	if remoteTrustChanged(file.RemoteSettings, live.RemoteSettings) || file.RemoteSettings.Enabled != live.RemoteSettings.Enabled {
		return errors.New("remote settings changes require restart")
	}
	if err := writeServeConfig(s.cfgPath, file); err != nil {
		return err
	}
	if s.cfg.RemoteSettings.Enabled && !live.RemoteSettings.Enabled {
		s.remoteAuth.disable()
	}
	s.cfg = live
	if s.state != nil {
		s.state.prune(live.Devices) // odstranjena naprava: brez zgodovine priklopov, seje označene
	}
	for _, c := range commit { // pod s.mu, šele ko sta oba prehoda uspela
		c()
	}
	return nil
}

func (s *server) serve(ln net.Listener) error {
	remote, err := s.startRemoteSettings()
	if err != nil {
		return err
	}
	if remote != nil {
		defer remote.Close()
	}
	// Brez ReadTimeout/WriteTimeout: prekinila bi dolge odgovore agenta (telo ima rok v handle).
	srv := &http.Server{Handler: s, ReadHeaderTimeout: 30 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 64 << 10,
		ErrorLog: log.New(io.Discard, "", 0),
		ConnContext: func(ctx context.Context, c net.Conn) context.Context {
			return context.WithValue(ctx, connKey{}, c.(*serveConn))
		}}
	srv.SetKeepAlivesEnabled(false) // ena zahteva na povezavo, kot router na macOS
	l := &serveListener{Listener: ln, conns: make(chan net.Conn), done: make(chan struct{})}
	go s.acceptLoop(l)
	go s.state.saveEvery(time.Minute)
	go func() { // konec (systemd, Ctrl+C): zgodovina na disk
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
		<-sig
		if remote != nil {
			remote.Close()
			s.remoteAuth.disable()
		}
		s.shutdown(srv, shutdownDeadline)
		os.Exit(0)
	}()
	err = srv.Serve(l)
	if errors.Is(err, http.ErrServerClosed) {
		select {} // SIGTERM: shutdown() is draining and then exits the process; Serve returns at once, the process must not
	}
	return err
}

// shutdownDeadline: how long SIGTERM lets running requests finish; shorter than the compose stop_grace_period (45 s).
const shutdownDeadline = 30 * time.Second

// shutdown: stop admission (the listener closes), let running requests finish until the deadline, cut the rest (their
// contexts end, agent runs are cancelled), and only then close the core database and save the state.
func (s *server) shutdown(srv *http.Server, deadline time.Duration) {
	s.log.Print("shutting down: no new requests, waiting up to " + deadline.String() + " for running ones")
	s.stopUpstreamAuto() // no new automatic push during the drain (idempotent: closeCore calls it too)
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		s.log.Print("shutdown deadline reached, cutting the remaining requests")
		srv.Close()
		time.Sleep(200 * time.Millisecond) // cancelled handlers release the database
	}
	s.closeCore()
	s.state.save()
	s.dropTempRoot()
	s.log.Print("shutdown complete")
}

// acceptLoop: napaka sprejema (npr. preveč odprtih datotek) → počakaj in poskusi znova; konec le ob zaprtem poslušanju.
// Največ 256 povezav hkrati v rokovanju in 1024 skupaj; ostale se takoj zaprejo.
func (s *server) acceptLoop(l *serveListener) {
	defer close(l.done)
	sem, total := make(chan struct{}, 256), make(chan struct{}, 1024)
	delay := 5 * time.Millisecond
	for {
		raw, err := l.Listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			time.Sleep(delay)
			delay = min(2*delay, time.Second)
			continue
		}
		delay = 5 * time.Millisecond
		select {
		case total <- struct{}{}:
		default:
			raw.Close()
			continue
		}
		select {
		case sem <- struct{}{}:
		default:
			raw.Close()
			<-total
			continue
		}
		go func() {
			c := s.accept(raw)
			<-sem
			if c == nil {
				<-total
				return
			}
			c.release = func() { <-total }
			select {
			case l.conns <- c:
			case <-l.done:
				c.Close()
			}
		}()
	}
}

// serveListener: http.Server dobi le povezave po rokovanju (in dokazu naprave).
type serveListener struct {
	net.Listener
	conns chan net.Conn
	done  chan struct{} // zaprt, ko se acceptLoop konča
}

func (l *serveListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

type connKey struct{}

// serveConn: navaden HTTP (loopback) ali okvirji Noise; device je iz dokaza naprave (nil: starejši minigw ali navaden HTTP).
type serveConn struct {
	net.Conn
	br      *bufio.Reader
	sess    *noiseSession
	pending []byte // dešifrirano, še ne prebrano
	wmu     sync.Mutex
	peer    string
	device  *serveDevice
	release func() // sprosti mesto v skupni omejitvi povezav
	once    sync.Once
}

func (c *serveConn) Close() error {
	c.once.Do(func() {
		if c.release != nil {
			c.release()
		}
	})
	return c.Conn.Close()
}

func (c *serveConn) loopback() bool { ip := net.ParseIP(c.peer); return ip != nil && ip.IsLoopback() }

func (c *serveConn) readFrame() error {
	var n [2]byte
	if _, err := io.ReadFull(c.br, n[:]); err != nil {
		return err
	}
	ct := make([]byte, int(n[0])<<8|int(n[1]))
	if _, err := io.ReadFull(c.br, ct); err != nil {
		return err
	}
	p, err := c.sess.receive.open(ct, nil)
	if err != nil {
		return err
	}
	c.pending = append(c.pending, p...)
	return nil
}

func (c *serveConn) Read(p []byte) (int, error) {
	if c.sess == nil {
		return c.br.Read(p)
	}
	for len(c.pending) == 0 {
		if err := c.readFrame(); err != nil {
			return 0, err
		}
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

func (c *serveConn) Write(p []byte) (int, error) {
	if c.sess == nil {
		return c.Conn.Write(p)
	}
	c.wmu.Lock() // šifriranje + pošiljanje skupaj: vrstni red okvirjev ostane
	defer c.wmu.Unlock()
	if _, err := c.Conn.Write(frames(p, c.sess.send)); err != nil {
		return 0, err
	}
	return len(p), nil
}

// accept: prvi bajti »MGW2« = Noise, sicer navaden HTTP le z loopback. nil = povezava zavrnjena in zaprta.
func (s *server) accept(raw net.Conn) *serveConn {
	host, _, _ := net.SplitHostPort(raw.RemoteAddr().String())
	c := &serveConn{Conn: raw, br: bufio.NewReaderSize(raw, 64<<10), peer: host}
	if !c.loopback() && !s.conf().clientAllowed(host) { // dovoljeni odjemalci (IP); loopback vedno
		raw.Close()
		return nil
	}
	raw.SetDeadline(time.Now().Add(10 * time.Second)) // zastalo rokovanje
	head, err := c.br.Peek(4)
	switch {
	case err != nil:
	case bytes.Equal(head, noiseMagic):
		if c.handshake(s.key) == nil {
			raw.SetDeadline(time.Time{})
			return c
		}
	case string(head) == "MGW1":
		s.log.Printf("%s refused: ChaCha20 (MGW1) connection; this gateway supports MGW2 (AES-GCM) only: update minigw", strconv.Quote(host))
	case !c.loopback() && s.conf().AllowPlainRemote: // izrecno vklopljeno: brez šifriranja in brez ključa naprave
		raw.SetDeadline(time.Time{})
		return c
	case !c.loopback():
		body := `{"type":"error","error":{"type":"permission_error","message":"Unencrypted connections from other computers are off: use minigw connect with the gateway key"}}`
		fmt.Fprintf(raw, "HTTP/1.1 426 Upgrade Required\r\nContent-Type: application/json\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(body), body)
	default:
		raw.SetDeadline(time.Time{})
		return c
	}
	raw.Close()
	return nil
}

func (c *serveConn) handshake(key *ecdh.PrivateKey) error {
	msg := make([]byte, 4+handshakeLen)
	if _, err := io.ReadFull(c.br, msg); err != nil {
		return err
	}
	reply, sess, err := respond(msg[4:], key)
	if err != nil {
		return err // napačen ključ routerja ali poškodovano sporočilo
	}
	if _, err := c.Conn.Write(reply); err != nil {
		return err
	}
	c.sess = sess
	return c.readDevice()
}

// readDevice: »DEV1« + javni ključ (32) + podpis (64) + dolžina imena (1) + ime na začetku podatkov (kot Noise.readDevice).
// Brez »DEV1« (starejši minigw) podatki ostanejo za HTTP; ponarejen podpis → napaka.
func (c *serveConn) readDevice() error {
	need := func(n int) error {
		for len(c.pending) < n {
			if err := c.readFrame(); err != nil {
				return err
			}
		}
		return nil
	}
	if err := need(1); err != nil {
		return err
	}
	for i := 0; i < len(deviceMagic); i++ {
		if err := need(i + 1); err != nil {
			return err
		}
		if c.pending[i] != deviceMagic[i] {
			return nil
		}
	}
	fixed := len(deviceMagic) + 32 + 64 + 1
	if err := need(fixed); err != nil {
		return err
	}
	n := int(c.pending[fixed-1])
	if err := need(fixed + n); err != nil {
		return err
	}
	pub, sig, name := c.pending[4:36], c.pending[36:100], c.pending[fixed:fixed+n]
	msg := append(append([]byte("minigw-device"), c.sess.hash...), name...)
	if !ed25519.Verify(ed25519.PublicKey(pub), msg, sig) {
		return errors.New("invalid device proof")
	}
	c.device = &serveDevice{ID: base64url(pub), Name: cleanDeviceName(string(name))}
	c.pending = c.pending[fixed+n:]
	return nil
}

// --- HTTP ---

type req struct {
	reasoning string // applied provider request option
	*http.Request
	conn         *serveConn
	body         []byte
	rid          string
	applied      *appliedLimits   // #46a: omejitve izvajanja agenta (runAgent, runCLI)
	project      *projectCtx      // 0.6.0: project of this agent request (attachProject)
	event        *core.UsageEvent // 0.6.0: the usage event of this model request (serve_usage.go)
	provider     string           // provider of the model request, for its usage event
	tokenSource  string           // "estimated" when the agent gives no counts
	deferLabels  bool             // HTTP handlers enqueue only after Do returns
	evDispatched bool             // execution or the upstream request began: only then is there an event
	evStarted    time.Time        // when it began: the event's execution time runs from here, not from admission
	errKind      string           // why a request that was answered with a success status still failed (usage event)
}

func (r *req) h(name string) string { return r.Header.Get(name) }

// owner: lastnik map te zahteve: naprava, »local« za loopback brez naprave, sicer "" (do map ne pride).
func (r *req) owner() string {
	switch {
	case r.conn.device != nil:
		return r.conn.device.ID
	case r.conn.loopback():
		return "local"
	}
	return ""
}

func (s *server) ServeHTTP(w http.ResponseWriter, hr *http.Request) {
	start := time.Now()
	b := make([]byte, 16)
	rand.Read(b)
	r := &req{Request: hr, conn: hr.Context().Value(connKey{}).(*serveConn), rid: fmt.Sprintf("req_%x", b)}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	var uw *usageWriter
	if hr.Method == "POST" && hr.URL.Path == "/v1/messages" {
		uw = &usageWriter{ResponseWriter: w}
		w = uw
	}
	status, model := s.handle(w, r)
	s.endEvent(r, status, uw)
	if uw != nil && model != "" { // le zahteva, ki je prišla do modela (overjena, dovoljena naprava)
		s.recordSession(r, model, status, time.Since(start), uw.in, uw.out)
	}
	if model != "" {
		s.recordActivity(r, model, status, start)
	}
	if hr.URL.Path == "/minigw/share/next" && status == 204 {
		return // long poll vsakih 25 s: brez vrstice
	}
	who := r.conn.peer
	if d := r.conn.device; d != nil {
		who += " " + strconv.Quote(d.Name)
	}
	if p := runOf(r); p != nil { // L3: vprašal ga je agent tega prehoda
		who += " via=" + p.via()
	}
	if model == "" {
		model = "-"
	}
	s.log.Printf("%s %s %s %s model=%s status=%d %dms bytes=%d", r.rid, who, strconv.Quote(hr.Method), strconv.Quote(hr.URL.Path),
		strconv.Quote(model), status, time.Since(start).Milliseconds(), len(r.body))
}

// bigBodies: zahteve s telesom do 64 MB (kot router na macOS); ostale do 1 MB.
var bigBodies = map[string]bool{"PUT /minigw/sync/file": true, "PUT /minigw/worktree/bundle": true, "POST /v1/messages": true, "POST /v1/messages/count_tokens": true}

// handle: overitev in naprava pred branjem telesa; telo z rokom (brez ReadTimeout, ki bi prekinil dolg odgovor).
func (s *server) handle(w http.ResponseWriter, r *req) (int, string) {
	switch r.Method + " " + r.URL.Path {
	case "GET /health/live":
		live := map[string]string{"status": "ok"}
		if s.coreErr != nil { // the process lives, but projects, KB and usage do not (the container healthcheck fails on it)
			live["core"] = "off"
		}
		return writeJSON(w, r.rid, 200, live), ""
	case "GET /health/ready":
		if !s.authorized(r) && !(r.conn.loopback() && loopbackHost(r)) { // L2, #42: le temu računalniku (ne DNS rebinding) ali z žetonom
			return writeJSON(w, r.rid, 200, map[string]any{"status": "ok"}), ""
		}
		providers := map[string]bool{"claude-cli": len(s.claudeExe()) > 0}
		// kot catalog.status na Macu: nov poskus po napaki (največ 2 s), sicer ostane zastarel ✗
		s.loadGateways()
		for _, g := range s.conf().Gateways { // vklopljeni ponudniki: modeli naloženi (kot catalog.status na Macu)
			if !g.Disabled {
				providers[g.Name] = s.gateways.ready(g.Name)
			}
		}
		return writeJSON(w, r.rid, 200, map[string]any{"status": "ok", "providers": providers, "version": version}), ""
	}
	if coreapi.MachineScheme(r.Header) {
		return s.machineHTTP(w, r), ""
	}
	if r.URL.Path == adminPrefix || strings.HasPrefix(r.URL.Path, adminPrefix+"/") {
		return s.adminHTTP(w, r), ""
	}
	if r.URL.Path == "/minigw/settings" || r.URL.Path == "/minigw/settings/login" || r.URL.Path == "/minigw/settings/logout" ||
		r.URL.Path == "/minigw/settings/pick" || r.URL.Path == "/favicon.ico" {
		return s.settingsHTTP(w, r), ""
	}
	if coreapi.IsMemberPath(r.URL.Path) {
		return s.projectHTTP(w, r), "" // its own token, device and principal rules (serve_core.go)
	}
	if r.h(agentChainHeader) != "" && runOf(r) == nil { // veriga agentov je le v prehodu; od zunaj je ponarejena
		return writeError(w, r.rid, 400, "The "+agentChainHeader+" header is not accepted"), ""
	}
	if !s.authorized(r) && !s.localApp(r) {
		return writeError(w, r.rid, 401, "Invalid or missing token"), ""
	}
	if !s.conf().deviceAllowed(r.conn.device, r.conn.loopback()) {
		if d := r.conn.device; d != nil {
			s.addPending(*d, r.conn.peer, cleanDeviceName(r.Header.Get("X-Minigw-Client")))
			s.log.Printf("%s refused unknown device %q %s; compare the ID with the client, then to allow it run: minigw gw devices allow %s", r.rid, d.Name, d.ID, d.ID)
			return writeError(w, r.rid, 403, deviceRefusal(*d)), ""
		}
		return writeError(w, r.rid, 403, "This gateway needs a device key: update minigw and run minigw connect again"), ""
	}
	// Zgodovina dovoljene naprave tudi prek loopbacka (profil 127.0.0.1); neznana na loopbacku nima zgodovine.
	if d := r.conn.device; d != nil && (!r.conn.loopback() || s.conf().listed(d.ID)) {
		s.deviceSeen(*d, r.conn.peer, cleanDeviceName(r.Header.Get("X-Minigw-Client")))
	}
	limit := int64(1 << 20)
	if bigBodies[r.Method+" "+r.URL.Path] {
		limit = maxSyncFile
	}
	if !readBody(w, r, limit) {
		return writeError(w, r.rid, 413, "Request body too large or too slow"), ""
	}
	return s.route(w, r)
}

func readBody(w http.ResponseWriter, r *req, limit int64) bool {
	rc := http.NewResponseController(w)
	rc.SetReadDeadline(time.Now().Add(120 * time.Second))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	rc.SetReadDeadline(time.Time{})
	r.body = body
	return err == nil
}

func writeJSON(w http.ResponseWriter, rid string, status int, obj any) int {
	data, _ := json.Marshal(obj)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("request-id", rid)
	w.WriteHeader(status)
	w.Write(data)
	return status
}

func writeError(w http.ResponseWriter, rid string, status int, msg string) int {
	return writeJSON(w, rid, status, errorBody(status, msg))
}

func errorBody(status int, msg string) map[string]any {
	return map[string]any{"type": "error", "error": map[string]string{"type": errType(status), "message": msg}}
}

func errType(status int) string {
	t := map[int]string{401: "authentication_error", 403: "permission_error", 404: "not_found_error", 413: "request_too_large",
		429: "rate_limit_error", 529: "overloaded_error"}[status]
	if t == "" {
		t = "invalid_request_error"
		if status >= 500 {
			t = "api_error"
		}
	}
	return t
}

func writeStatus(w http.ResponseWriter, status int, ctype string, body []byte) int {
	if ctype != "" {
		w.Header().Set("Content-Type", ctype)
	}
	w.WriteHeader(status)
	w.Write(body)
	return status
}

// localApps: »Allow this user's apps without a token« (privzeto izklopljeno).
func (c serveConfig) localApps() bool { return c.AllowLocalApps != nil && *c.AllowLocalApps }

// localPeer: odjemalec na loopbacku je proces tega uporabnika in ni agent prehoda (peer_*.go); testi ga zamenjajo.
var localPeer = sameUserPeer

// localApp: zahteva za modele brez žetona od aplikacije tega uporabnika na tem računalniku. Brskalnik je ne more poslati:
// glava anthropic-version ali x-api-key zahteva CORS preflight (prehod ne pošlje glav CORS), Host je loopback (ne DNS
// rebinding), brez Origin (stran z istim izvorom, npr. nastavitve). Drugi uporabniki in oddaljeni odjemalci: žeton.
func (s *server) localApp(r *req) bool {
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/models", "POST /v1/messages", "POST /v1/messages/count_tokens":
	default:
		return false
	}
	if !s.conf().localApps() || !r.conn.loopback() || r.h("origin") != "" || (r.h("anthropic-version") == "" && r.h("x-api-key") == "") ||
		!loopbackHost(r) {
		return false
	}
	ours, ok1 := r.conn.LocalAddr().(*net.TCPAddr)
	peer, ok2 := r.conn.RemoteAddr().(*net.TCPAddr)
	return ok1 && ok2 && localPeer(ours, peer)
}

// loopbackHost: glava Host je localhost ali loopback IP (zahteva ni prišla prek DNS rebindinga).
func loopbackHost(r *req) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(r.Host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func (s *server) authorized(r *req) bool {
	given := strings.TrimPrefix(r.h("authorization"), "Bearer ")
	if r.h("authorization") == "" {
		given = r.h("x-api-key")
	}
	return given != "" && subtle.ConstantTimeCompare([]byte(given), []byte(s.conf().Token)) == 1
}

// route: po overitvi, napravi in branju telesa.
func (s *server) route(w http.ResponseWriter, r *req) (int, string) {
	path := r.URL.Path
	dev := r.owner()
	key := r.h("x-share-key")
	if !s.scratchGate.TryRLock() { // premik Scratch: nove seje in zahteve počakajo
		return writeError(w, r.rid, 503, scratchMovingMsg), ""
	}
	defer s.scratchGate.RUnlock()
	if s.scratchOther.Load() { // N4: mapa drugega prehoda
		c := s.conf()
		return writeError(w, r.rid, 503, "Gateway: "+scratchOtherMsg(c.Scratch, scratchState(c.Scratch, c.Instance))), ""
	}
	switch r.Method + " " + path {
	case "GET /v1/models":
		return writeJSON(w, r.rid, 200, s.modelList()), ""
	case "GET /minigw/v1/running": // the asking device's own running requests (minigw running); nothing of other devices
		return writeJSON(w, r.rid, 200, map[string]any{"running": s.activity.running(dev)}), ""
	case "POST /v1/messages", "POST /v1/messages/count_tokens":
		return s.messages(w, r)

	case "POST /minigw/share":
		session, cwd := r.h("x-claude-mini-session"), r.h("x-claude-mini-cwd")
		if session == "" || cwd == "" {
			return writeError(w, r.rid, 400, "Missing session or cwd"), ""
		}
		work := r.h("x-claude-mini-work")
		if work != "sync" && work != "worktree" { // brez priklopa WebDAV in mape SMB na Windows in Linux
			s.hub.refuse(session)
			return writeError(w, r.rid, 400, refusedDirect), ""
		}
		owner := dev
		if owner == "" {
			return writeError(w, r.rid, 400, "Sync needs an encrypted connection with a device key (run minigw connect again)"), ""
		}
		if work == "worktree" { // golo zrcalo v scratch/repos/<naprava>/<repo>.git, kloni v scratch/worktrees (serve_worktree.go)
			if r.h("x-share-mode") == "ro" {
				return writeError(w, r.rid, 400, "Worktree mode needs a writable git repository that contains the folder"), ""
			}
			if _, err := gitExe(); err != nil {
				return writeError(w, r.rid, 400, "Worktree mode: git is not installed on the gateway"), ""
			}
			t, err := worktreeTree(s.conf().Scratch, owner, r.h("x-worktree-top"), cwd)
			if err != nil {
				return writeError(w, r.rid, 400, err.Error()), ""
			}
			if tooManyCopies(t.worktrees) {
				return writeError(w, r.rid, 429, fmt.Sprintf("This device already has %d repositories on the gateway; unused ones expire after 30 days", maxCopies)), ""
			}
			k, ok := s.hub.registerTree(session, cwd, key, t, dev)
			if !ok {
				return writeError(w, r.rid, 409, "Session already has a folder"), ""
			}
			return writeJSON(w, r.rid, 200, map[string]string{"key": k}), ""
		}
		ro := r.h("x-share-mode") == "ro"
		suffix := ""
		if ro {
			suffix = "-ro" // samo za branje: ločena kopija
		}
		copyDir := filepath.Join(s.conf().scratch("sync"), owner, sha256Hex([]byte(cwd))[:16]+suffix)
		if tooManyCopies(copyDir) {
			return writeError(w, r.rid, 429, fmt.Sprintf("This device already has %d synced folders on the gateway; unused ones expire after 14 days; the owner can remove one with `minigw gw sync remove`", maxCopies)), ""
		}
		k, ok := s.hub.register(session, cwd, key, ro, copyDir, dev)
		if !ok {
			return writeError(w, r.rid, 409, "Session already has a folder"), ""
		}
		reply := map[string]any{"key": k}
		if c := s.conf().cappedKinds("sync"); !ro && len(c) > 0 { // #60; worktree ni nikoli omejen
			reply["capped"] = c
		}
		return writeJSON(w, r.rid, 200, reply), ""
	case "DELETE /minigw/share":
		s.hub.unregister(key, dev)
		return writeStatus(w, 204, "", nil), ""
	case "GET /minigw/share/next":
		job, ok := s.hub.poll(r.Context(), key, dev)
		if !ok {
			return writeError(w, r.rid, 404, "No such share"), ""
		}
		if job == nil {
			return writeStatus(w, 204, "", nil), ""
		}
		return writeJSON(w, r.rid, 200, job), ""
	case "POST /minigw/share/reply":
		var rep davReply
		if json.Unmarshal(r.body, &rep) != nil {
			return writeError(w, r.rid, 400, "Bad reply"), ""
		}
		if !s.hub.reply(key, dev, rep) {
			return writeStatus(w, 404, "", nil), ""
		}
		return writeStatus(w, 204, "", nil), ""
	case "POST /minigw/sync/manifest":
		var files []syncEntry
		if json.Unmarshal(r.body, &files) != nil {
			return writeError(w, r.rid, 400, "Bad manifest"), ""
		}
		if why := syncOverQuota(files); why != "" { // #1, #9: odjemalec ne napolni diska
			return writeError(w, r.rid, 413, why), ""
		}
		s.hub.expireCopies(s.conf().scratch("sync"), time.Now())
		need, kept, ok := s.hub.syncManifest(key, files, r.h("x-sync-exec") != "none", dev)
		if !ok {
			return writeError(w, r.rid, 404, "No such share"), ""
		}
		return writeJSON(w, r.rid, 200, map[string][]string{"need": need, "kept": kept}), ""
	case "PUT /minigw/worktree/bundle":
		part, err := strconv.Atoi(r.h("x-part"))
		if err != nil {
			part = -1
		}
		return writeStatus(w, s.hub.worktreePut(key, part, parseNested(r.h("x-nested")), r.body, dev), "", nil), ""
	case "GET /minigw/worktree/result":
		data, st, why := s.hub.worktreeResult(key, dev, parseNested(r.h("x-nested")))
		if st != 200 {
			return writeError(w, r.rid, st, why), ""
		}
		return writeStatus(w, 200, "application/octet-stream", data), ""
	case "PUT /minigw/sync/file":
		p, _ := url.PathUnescape(r.h("x-sync-path"))
		return writeStatus(w, s.hub.syncPut(key, p, r.body, dev), "", nil), ""
	case "GET /minigw/sync/changes":
		ch, ok := s.hub.syncChanges(key, dev)
		if !ok {
			return writeError(w, r.rid, 404, "No such share"), ""
		}
		return writeJSON(w, r.rid, 200, ch), ""
	case "GET /minigw/sync/file":
		p, _ := url.PathUnescape(r.h("x-sync-path"))
		data, ok := s.hub.syncGet(key, p, dev)
		if !ok {
			return writeError(w, r.rid, 404, "No such file"), ""
		}
		return writeStatus(w, 200, "application/octet-stream", data), ""
	case "POST /minigw/sync/ack":
		var paths []string
		if json.Unmarshal(r.body, &paths) != nil || !s.hub.syncAck(key, paths, dev) {
			return writeError(w, r.rid, 404, "No such share"), ""
		}
		return writeStatus(w, 204, "", nil), ""
	}
	return writeError(w, r.rid, 404, "Not found: "+r.Method+" "+path), ""
}

const refusedDirect = "this gateway supports --minigw-work=sync and worktree (no folder mount or native mode on Windows or Linux): run minigw with MINIGW_WORK=sync, worktree or auto"
