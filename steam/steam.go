// Package steam locates Steam (native or Flatpak), its libraries, installed apps, current account, Proton builds and
// compatibility tool choices, and edits the launch options and non-Steam shortcuts Steam keeps per account.
package steam

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Rethunk-Tech/go-desktopenv/flatpak"
	"github.com/Rethunk-Tech/go-desktopenv/userdirs"
	"github.com/Rethunk-Tech/go-safefs"

	"github.com/Rethunk-Tech/vdf/v2"
)

// Status says whether a usable Steam was found.
type Status string

const (
	Found       Status = "found"
	FlatpakOnly Status = "flatpak-only"
	NotFound    Status = "not-found"
)

// Kind is how Steam is installed.
type Kind string

const (
	KindNative  Kind = ""
	KindFlatpak Kind = "flatpak"
)

// FlatpakID is Flathub's Steam application id.
const FlatpakID = "com.valvesoftware.Steam"

// Steam is a Steam install rooted at Root.
type Steam struct {
	Root string
	Kind Kind
}

// Account is a Steam login from config/loginusers.vdf.
type Account struct {
	ID          string
	AccountName string
	PersonaName string
}

// homeOr is home, or the user's own home when none was given: an empty home would make every candidate a path
// relative to the working directory.
func homeOr(home string) string {
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	return home
}

// FlatpakRoot is Flatpak Steam's Steam directory under home.
func FlatpakRoot(home string) string {
	return filepath.Join(userdirs.FlatpakApp(homeOr(home), FlatpakID), ".local", "share", "Steam")
}

// Roots are the native Steam folders searched, the user's own folders first.
func Roots(home string, extra ...string) []string {
	return append(slices.Clone(extra), candidates(homeOr(home))...)
}

// LocateAll returns every usable Steam, native first (the user's own folders before the usual ones), then Flatpak.
// A library on another drive (libraryfolder.vdf at its top, no libraryfolders.vdf) comes after every Steam, so Locate
// never picks it over one.
func LocateAll(home string, extra ...string) []Steam {
	var out, bare []Steam
	for _, root := range Roots(home, extra...) {
		apps := filepath.Join(root, "steamapps")
		if !safefs.IsDir(apps) {
			continue
		}
		st := Steam{Root: root, Kind: KindNative}
		if safefs.IsFile(filepath.Join(root, "libraryfolder.vdf")) && !safefs.IsFile(filepath.Join(apps, "libraryfolders.vdf")) {
			bare = append(bare, st)
		} else {
			out = append(out, st)
		}
	}
	if fp := FlatpakRoot(home); safefs.IsDir(filepath.Join(fp, "steamapps")) {
		out = append(out, Steam{Root: fp, Kind: KindFlatpak})
	}
	return append(out, bare...)
}

// Locate finds Steam for the given home directory. Native Steam wins when both exist.
func Locate(home string, extra ...string) (Steam, Status) {
	if all := LocateAll(home, extra...); len(all) > 0 {
		return all[0], Found
	}
	if safefs.IsDir(FlatpakRoot(home)) {
		return Steam{}, FlatpakOnly
	}
	return Steam{}, NotFound
}

// OverrideCommand is the flatpak override that grants Steam read-only access to dataDir, as a line for a POSIX shell:
// a path with a space or shell syntax is single-quoted, so pasting it grants that folder and runs nothing.
func OverrideCommand(dataDir string) string {
	return "flatpak override --user " + shellQuote("--filesystem="+dataDir+":ro") + " " + FlatpakID
}

var shellSafe = regexp.MustCompile(`^[A-Za-z0-9_@%+=:,./-]+$`)

func shellQuote(s string) string {
	if shellSafe.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// HasFilesystem reports whether `flatpak override --user --show` grants dataDir.
func HasFilesystem(show, dataDir string) bool {
	dataDir = filepath.Clean(dataDir)
	for line := range strings.SplitSeq(show, "\n") {
		key, val, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok || !strings.EqualFold(strings.TrimSpace(key), "filesystems") {
			continue
		}
		for part := range strings.SplitSeq(val, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			path, _, _ := strings.Cut(part, ":")
			path = strings.TrimSpace(path)
			switch path {
			case "host":
				return true
			case "home":
				home, err := os.UserHomeDir()
				if err != nil {
					continue
				}
				rel, err := filepath.Rel(filepath.Clean(home), dataDir)
				if err == nil && (rel == "." || filepath.IsLocal(rel)) {
					return true
				}
				continue
			}
			if safefs.SamePath(path, dataDir) {
				return true
			}
		}
	}
	return false
}

var runFlatpak = func(args ...string) ([]byte, error) {
	return flatpak.Command(context.Background(), "flatpak", args...).Output()
}

// ShowOverride is `flatpak override --user --show` for Steam. Tests replace runFlatpak.
func ShowOverride() (string, error) {
	out, err := runFlatpak("override", "--user", "--show", FlatpakID)
	return string(out), err
}

// GrantFilesystem runs the user override that grants Steam read-only access to dataDir.
func GrantFilesystem(dataDir string) error {
	_, err := runFlatpak("override", "--user", "--filesystem="+dataDir+":ro", FlatpakID)
	return err
}

// Libraries returns the library folder paths listed in libraryfolders.vdf, or the root itself when it has none, as a
// library on another drive does.
func (s Steam) Libraries() ([]string, error) {
	path := filepath.Join(s.Root, "steamapps", "libraryfolders.vdf")
	m, err := parseVDF(path)
	if errors.Is(err, os.ErrNotExist) && safefs.IsDir(filepath.Dir(path)) {
		return []string{s.Root}, nil
	}
	if err != nil {
		return nil, err
	}
	folders, ok := m["libraryfolders"].(map[string]any)
	if !ok {
		return nil, errors.New("libraryfolders.vdf has no libraryfolders section")
	}
	var paths []string
	for _, k := range libraryFolderOrder(folders, path) {
		e, ok := folders[k].(map[string]any)
		if !ok {
			continue
		}
		if p, ok := e["path"].(string); ok && filepath.IsAbs(p) {
			paths = append(paths, p)
		}
	}
	return paths, nil
}

// libraryFolderOrder is folders' keys in libraryfolders.vdf file order so InstallDir's first hit is stable when an
// app is in more than one library. Keys the file does not name are sorted, so a parse that drops order still has one
// sequence.
func libraryFolderOrder(folders map[string]any, vdfPath string) []string {
	seen := make(map[string]bool, len(folders))
	var keys []string
	for _, tok := range quotedTokens(vdfPath) {
		if _, ok := folders[tok]; ok && !seen[tok] {
			seen[tok] = true
			keys = append(keys, tok)
		}
	}
	var rest []string
	for k := range folders {
		if !seen[k] {
			rest = append(rest, k)
		}
	}
	slices.Sort(rest)
	return append(keys, rest...)
}

// quotedTokens is every double-quoted token of the text VDF at path in file order, or nil when it cannot be read.
func quotedTokens(path string) []string {
	body, err := safefs.ReadFileCapped(path, maxTextVDFBytes)
	if err != nil {
		return nil
	}
	var toks []string
	for i := 0; i < len(body); {
		if body[i] != '"' {
			i++
			continue
		}
		i++
		start := i
		for i < len(body) && body[i] != '"' {
			if body[i] == '\\' && i+1 < len(body) {
				i++
			}
			i++
		}
		toks = append(toks, string(body[start:min(i, len(body))]))
		i++
	}
	return toks
}

// InstallDir returns the install directory of appID, or "" when it is not installed or appID is not numeric.
func (s Steam) InstallDir(appID string) (string, error) {
	if !numericID(appID) {
		return "", nil
	}
	libs, err := s.Libraries()
	if err != nil {
		return "", err
	}
	for _, lib := range libs {
		m, err := parseVDF(filepath.Join(lib, "steamapps", "appmanifest_"+appID+".acf"))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		state, _ := m["AppState"].(map[string]any)
		name, _ := state["installdir"].(string)
		if name == "" || !filepath.IsLocal(name) {
			continue
		}
		dir := filepath.Join(lib, "steamapps", "common", name)
		if safefs.IsDir(dir) {
			return dir, nil
		}
	}
	return "", nil
}

// BuildID is the Steam build of appID installed in dir (a folder of its library's steamapps/common), the version Steam
// itself tracks; "" when dir is not in a Steam library or the app has no manifest.
func BuildID(dir, appID string) string {
	if !numericID(appID) {
		return ""
	}
	apps := filepath.Dir(filepath.Dir(dir))
	m, err := parseVDF(filepath.Join(apps, "appmanifest_"+appID+".acf"))
	if err != nil {
		return ""
	}
	state, _ := m["AppState"].(map[string]any)
	id, _ := state["buildid"].(string)
	return id
}

// CurrentAccount returns the login marked MostRecent in config/loginusers.vdf.
func (s Steam) CurrentAccount() (Account, error) {
	m, err := parseVDF(filepath.Join(s.Root, "config", "loginusers.vdf"))
	if err != nil {
		return Account{}, err
	}
	users, _ := m["users"].(map[string]any)
	// Older clients mark the signed-in account MostRecent; current ones (2026) keep only each account's last sign-in
	// Timestamp, so the newest one is the account in use. Two MostRecent=1 rows cannot be ordered by map iteration,
	// so they use Timestamp then SteamID64.
	var best, marked Account
	var bestAt, markedAt int64 = -1, -1
	haveMarked := false
	for id, u := range users {
		e, ok := u.(map[string]any)
		if !ok {
			continue
		}
		name, _ := vdfKey(e, "AccountName").(string)
		persona, _ := vdfKey(e, "PersonaName").(string)
		acct := Account{ID: id, AccountName: name, PersonaName: persona}
		ts, _ := vdfKey(e, "Timestamp").(string)
		at, tsErr := strconv.ParseInt(ts, 10, 64)
		if vdfKey(e, "MostRecent") == "1" {
			if tsErr != nil {
				at = -1
			}
			if !haveMarked || at > markedAt || at == markedAt && id < marked.ID {
				marked, markedAt, haveMarked = acct, at, true
			}
			continue
		}
		if tsErr == nil && (at > bestAt || at == bestAt && id < best.ID) {
			best, bestAt = acct, at
		}
	}
	if haveMarked {
		return marked, nil
	}
	if bestAt < 0 {
		return Account{}, ErrNoAccount
	}
	return best, nil
}

// vdfKey looks a key up the way Steam does, ignoring case: current clients write loginusers.vdf's "timestamp" in
// lower case where older ones wrote "Timestamp".
func vdfKey(m map[string]any, key string) any {
	if v, ok := m[key]; ok {
		return v
	}
	for k, v := range m {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return nil
}

// HeroArt returns the path of appID's library_hero.jpg, or "" when Steam has not cached it.
func (s Steam) HeroArt(appID string) string {
	if !numericID(appID) {
		return ""
	}
	cache := filepath.Join(s.Root, "appcache", "librarycache")
	// Newer Steam clients keep the art one folder deeper, under a content-hash name.
	nested, _ := filepath.Glob(filepath.Join(cache, appID, "*", "library_hero.jpg"))
	for _, p := range append([]string{
		filepath.Join(cache, appID, "library_hero.jpg"),
		filepath.Join(cache, appID+"_library_hero.jpg"),
	}, nested...) {
		if safefs.IsFile(p) {
			return p
		}
	}
	return ""
}

// The VDF parser has no size or depth limit, and a stack overflow cannot be recovered. Real files are under 100 KB
// and nest under 8 levels.
const (
	maxTextVDFBytes = 8 << 20
	maxTextVDFDepth = 32
)

func parseVDF(path string) (map[string]any, error) {
	body, err := safefs.ReadFileCapped(path, maxTextVDFBytes)
	if errors.Is(err, safefs.ErrTooLarge) {
		return nil, fmt.Errorf("%s is larger than %d bytes", filepath.Base(path), maxTextVDFBytes)
	}
	if err != nil {
		return nil, err
	}
	m, err := parseTextVDF(body)
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", filepath.Base(path), err)
	}
	return m, nil
}

// parseTextVDF parses a text VDF body after the checks that bound the parser: a NUL byte reads as the end of input,
// so it would silently truncate the document, and the parser recurses once per nested section.
func parseTextVDF(body []byte) (map[string]any, error) {
	if bytes.IndexByte(body, 0) >= 0 {
		return nil, errors.New("VDF contains a NUL byte")
	}
	depth, err := textVDFDepth(body)
	if err != nil {
		return nil, err
	}
	if depth > maxTextVDFDepth {
		return nil, fmt.Errorf("nests deeper than %d levels: %w", maxTextVDFDepth, ErrTooDeep)
	}
	return vdf.NewParser(bytes.NewReader(body)).Parse()
}

// textVDFDepth is the deepest run of unclosed braces over the tokens the parser reads, so a comment or a quoted
// brace never counts; a file scanVDF cannot tokenize is refused.
func textVDFDepth(b []byte) (int, error) {
	toks, err := scanVDF(b)
	if err != nil {
		return 0, err
	}
	depth, deepest := 0, 0
	for _, t := range toks {
		switch {
		case t.kind == '{':
			if depth++; depth > deepest {
				deepest = depth
			}
		case t.kind == '}' && depth > 0:
			depth--
		}
	}
	return deepest, nil
}

// steamID64Base is the offset between a SteamID64 and the account number naming its userdata folder.
const steamID64Base = 76561197960265728

// userConfigDir is the MostRecent account's userdata config folder, where localconfig.vdf and shortcuts.vdf live.
func (s Steam) userConfigDir() (string, error) {
	acct, err := s.CurrentAccount()
	if err != nil {
		return "", err
	}
	id64, err := strconv.ParseUint(acct.ID, 10, 64)
	if err != nil || id64 < steamID64Base {
		return "", fmt.Errorf("invalid Steam account id %q", acct.ID)
	}
	return filepath.Join(s.Root, "userdata", strconv.FormatUint(id64-steamID64Base, 10), "config"), nil
}

// ScreenshotsDir is the folder Steam keeps appID's screenshots in for the MostRecent account.
func (s Steam) ScreenshotsDir(appID string) (string, error) {
	if !numericID(appID) {
		return "", fmt.Errorf("invalid app id %q", appID)
	}
	cfg, err := s.userConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(cfg), "760", "remote", appID, "screenshots"), nil
}

// LaunchOptions returns appID's launch options from the MostRecent account's localconfig.vdf, or "" when none are set.
func (s Steam) LaunchOptions(appID string) (string, error) {
	dir, err := s.userConfigDir()
	if err != nil {
		return "", err
	}
	m, err := parseVDF(filepath.Join(dir, "localconfig.vdf"))
	if err != nil {
		return "", err
	}
	node := m
	for _, key := range []string{"UserLocalConfigStore", "Software", "Valve", "Steam", "apps", appID} {
		next, ok := child(node, key)
		if !ok {
			return "", nil
		}
		node = next
	}
	for k, v := range node {
		if s, ok := v.(string); ok && strings.EqualFold(k, "LaunchOptions") {
			return s, nil
		}
	}
	return "", nil
}

// child finds a nested section by key, ignoring case: Steam writes "Software" and "software" in different versions.
func child(m map[string]any, key string) (map[string]any, bool) {
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok && strings.EqualFold(k, key) {
			return sub, true
		}
	}
	return nil, false
}
