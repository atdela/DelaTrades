package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"candle/lang"
)

// A bundle is DelaTrader's setup in one JSON file, for another machine to
// take: the settings, with the watchlists, workspaces, indicator templates,
// drawings, alerts and notes they hold, and the user's own Pine scripts.
// What is this machine's alone stays out (machineOwn). The settings export
// one and import one; a sync folder, which iCloud Drive, OneDrive, Dropbox
// or Syncthing keeps alike on every machine, holds one that each machine
// writes as its setup changes and takes when another wrote it later.
type configBundle struct {
	App      string            `json:"app"`
	Version  int               `json:"version"`
	Saved    time.Time         `json:"saved"`
	Settings json.RawMessage   `json:"settings"`
	Scripts  map[string]string `json:"scripts,omitempty"` // by file name in the indicators folder
}

const (
	bundleApp        = "DelaTrader"
	bundleVersion    = 1
	bundleFile       = "Dela.ai-sync.json"
	legacyBundleFile = "OpenBar-sync.json"
)

// syncDelay is how long after a change the sync folder gets it, once for
// the changes that come together; syncEvery how often it is looked at.
var syncDelay, syncEvery = 2 * time.Second, 3 * time.Second

// syncer is the bundles' state: the dialogs asking for a file or a folder,
// and the sync folder's.
type syncer struct {
	watching bool
	folder   *syncFolder
	saveFile func(name string, data []byte) (string, error) // where an export goes, "" for none
	openFile func() ([]byte, error)                         // what to import, nil for none
	pickDir  func() (string, error)                         // the sync folder, "" for none
	pending  bool                                           // a push waits for syncDelay
	reading  bool                                           // the folder's bundle is being read
	mod      time.Time                                      // the folder's bundle as last read
	sum      [32]byte                                       // what the folder and this machine last had alike
	err      string                                         // why the folder does not sync
	offer    *syncOffer                                     // a folder chosen that holds a bundle already
}

// syncFolder shares only the last observed timestamp with the polling goroutine.
// Changing directories retires the poller, including its timer.
type syncFolder struct {
	dir  string
	stop chan struct{}
	mod  atomic.Pointer[time.Time]
}

// syncOffer is a sync folder chosen that holds a bundle: whose setup to
// keep, the folder's or this machine's, is the user's to say.
type syncOffer struct {
	dir string
	b   configBundle
	s   settings
}

// machineOwn is s with what is this machine's alone as from has it: the
// 快期 login, the OANDA account and its token, the local API and the sync
// folder. A token trades the account, live ones included, so it stays with
// the machine the settings page says keeps it: never in an export, never in
// a sync folder another machine's setup is read from.
func machineOwn(s, from settings) settings {
	s.TqUser, s.TqPass = from.TqUser, from.TqPass
	s.Oanda = from.Oanda
	s.LocalAPI, s.LocalAPIPort = from.LocalAPI, from.LocalAPIPort
	s.SyncDir, s.SyncAt = from.SyncDir, from.SyncAt
	s.TradeNotify.Webhook = from.TradeNotify.Webhook
	s.AutoTrade.SignalWebhook = from.AutoTrade.SignalWebhook
	return s
}

// bundle is the setup as it is, saved at saved, and the sum of what it
// holds, whenever saved.
func (a *application) bundle(saved time.Time) ([]byte, [32]byte, error) {
	b := configBundle{App: bundleApp, Version: bundleVersion}
	var err error
	if b.Settings, err = json.Marshal(machineOwn(a.current(), settings{})); err != nil {
		return nil, [32]byte{}, err
	}
	if dir := a.indicatorsDir(); dir != "" {
		files, _ := readScripts(dir, nil)
		for p, f := range files {
			if b.Scripts == nil {
				b.Scripts = map[string]string{}
			}
			b.Scripts[filepath.Base(p)] = f.src
		}
	}
	held, _ := json.Marshal(b)
	b.Saved = saved
	data, err := json.MarshalIndent(b, "", "  ")
	return data, sha256.Sum256(held), err
}

// parseBundle reads a bundle, refusing what is not one this version takes.
func parseBundle(data []byte) (configBundle, settings, error) {
	var b configBundle
	if err := json.Unmarshal(data, &b); err != nil || (b.App != bundleApp && b.App != "OpenBar" && b.App != "Dela.ai") {
		return b, settings{}, errors.New(lang.T("这不是 DelaTrader 的配置文件"))
	}
	if b.Version < 1 || b.Version > bundleVersion {
		return b, settings{}, errors.New(lang.T("这个配置文件来自更新版本的 DelaTrader，请先升级"))
	}
	if !bytes.HasPrefix(bytes.TrimSpace(b.Settings), []byte("{")) {
		return b, settings{}, errors.New(lang.T("配置文件里没有设置"))
	}
	for name := range b.Scripts {
		if name != filepath.Base(name) || strings.ContainsAny(name, "/\\") || strings.HasPrefix(name, ".") || !strings.EqualFold(filepath.Ext(name), ".pine") {
			return b, settings{}, errors.New(lang.F("配置文件里的脚本名不对：%s", name))
		}
	}
	return b, parseSettings(b.Settings), nil
}

// takeBundle makes b, with its settings s, the setup here: its scripts go
// into the indicators folder, over those named alike, then its settings
// over these, but for this machine's own, the charts opening again on
// theirs. The scripts written, nothing else can fail halfway.
func (a *application) takeBundle(b configBundle, s settings) error {
	dir := a.indicatorsDir()
	if len(b.Scripts) > 0 {
		if dir == "" {
			return errors.New(lang.T("没有放指标的文件夹"))
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		for name, src := range b.Scripts {
			if err := writeAtomic(filepath.Join(dir, name), []byte(src)); err != nil {
				return err
			}
		}
	}
	for _, c := range a.allCells() { // the tabs not shown keep their feeds too
		a.on(c, a.park)
	}
	a.set = machineOwn(s, a.set)
	// A bundle holds the one chart area: its charts are the one tab.
	a.set.Tab, a.set.Tabs = 0, nil
	a.set.Tabs = tabsOf(a.set)
	applyTheme(a.set.Chart.Theme)
	a.cells = nil
	for _, cs := range a.set.Charts {
		a.cells = append(a.cells, newCell(cs, a.set.Chart))
	}
	a.tabs = []*tab{{tabSettings: a.set.Tabs[0], cells: a.cells}}
	a.active, a.maxed, a.sel, a.creating, a.paper = a.set.Active, -1, 0, nil, paperForm{}
	a.cell = a.activeCell()
	a.nextID, a.alertID, a.noteID = maxDrawingID(a.set.Drawings), maxAlertID(a.set.Alerts), maxNoteID(a.set.Notes)
	if dir != "" {
		files, _ := readScripts(dir, nil)
		a.takeScripts(files, true) // on the charts where the settings have them, and fixed there
	}
	for _, c := range a.cells[:a.shownCells()] {
		a.on(c, func() { a.open(c.symbol, c.interval) })
	}
	if a.stopWatch != nil { // following quotes: now the bundle's watchlist's and alerts'
		a.watchQuotes()
	}
	return nil
}

// exportBundle saves the setup where the user says.
func (a *application) exportBundle() {
	if a.syncer.saveFile == nil {
		return
	}
	data, _, err := a.bundle(time.Now().UTC())
	path := ""
	if err == nil {
		path, err = a.syncer.saveFile("Dela.ai-"+time.Now().Format("20060102")+".json", data)
	}
	switch {
	case err != nil:
		a.notify(lang.F("配置没导出上：%s", err), "")
	case path != "":
		a.notify(lang.F("已导出配置：%s", path), "")
	}
}

// importBundle takes the bundle the user picks, the setup it replaces kept
// beside the settings (backup). The settings dialog it is picked from
// closes: what it showed is gone.
func (a *application) importBundle() {
	if a.syncer.openFile == nil {
		return
	}
	data, err := a.syncer.openFile()
	if err != nil {
		a.notify(lang.F("配置没导入：%s", err), "")
		return
	}
	if data == nil {
		return
	}
	b, s, err := parseBundle(data)
	if err == nil {
		err = a.replaceSetup(b, s)
	}
	if err != nil {
		a.notify(lang.F("配置没导入：%s", err), "")
		return
	}
	a.save()
}

// replaceSetup closes the settings dialog and takes b, the setup there was
// written to a backup first.
func (a *application) replaceSetup(b configBundle, s settings) error {
	backup := a.backup()
	a.editing, a.dialog = false, false
	if err := a.takeBundle(b, s); err != nil {
		return err
	}
	if backup != "" {
		a.notify(lang.F("已换成另一份配置，原来的备份在 %s", backup), "")
	} else {
		a.notify(lang.T("已换成另一份配置"), "")
	}
	return nil
}

// backup writes the setup as it is beside the settings file, before
// another's replaces it, and returns where; "" when it could not.
func (a *application) backup() string {
	if a.file == "" {
		return ""
	}
	path := filepath.Join(filepath.Dir(a.file), "Dela.ai-backup.json")
	data, _, err := a.bundle(time.Now().UTC())
	if err != nil || writeAtomic(path, data) != nil {
		return ""
	}
	return path
}

// syncBundlePath is the bundle in dir: the Dela.ai-sync.json file when there is one,
// otherwise the old OpenBar-sync.json, moved over it on the first sync so a
// folder keeps working. If the move is refused, the old file stays in use.
func syncBundlePath(dir string) string {
	newFile := filepath.Join(dir, bundleFile)
	if _, err := os.Stat(newFile); err == nil {
		return newFile
	}
	oldFile := filepath.Join(dir, legacyBundleFile)
	if _, err := os.Stat(oldFile); err != nil {
		return newFile
	}
	if err := os.Rename(oldFile, newFile); err == nil {
		return newFile
	}
	return oldFile
}

// usableDir is why the setup cannot sync through dir, nil when it can.
func usableDir(dir string) error {
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return errors.New(lang.F("找不到文件夹 %s", dir))
	}
	f, err := os.CreateTemp(dir, ".openbar-*")
	if err != nil {
		return errors.New(lang.F("这个文件夹写不进去：%s", err))
	}
	f.Close()
	os.Remove(f.Name())
	return nil
}

// chooseSyncDir syncs the setup through dir. A folder holding a bundle
// already, from another machine, waits for the user to say whose setup to
// keep (syncOffer).
func (a *application) chooseSyncDir(dir string) {
	a.syncer.err, a.syncer.offer = "", nil
	if err := usableDir(dir); err != nil {
		a.syncer.err = err.Error()
		return
	}
	if data, err := os.ReadFile(syncBundlePath(dir)); err == nil {
		b, s, err := parseBundle(data)
		if err != nil {
			a.syncer.err = lang.F("文件夹里的 %s 读不出来：%s", bundleFile, err)
			return
		}
		a.syncer.offer = &syncOffer{dir, b, s}
		return
	}
	a.set.SyncDir, a.set.SyncAt, a.syncer.sum = dir, time.Time{}, [32]byte{}
	a.updateSyncWatch()
	a.pushSync()
}

// settleOffer syncs through the folder offered: theirs takes the setup it
// holds, else this machine's goes over it.
func (a *application) settleOffer(theirs bool) {
	o := a.syncer.offer
	a.syncer.offer = nil
	if o == nil {
		return
	}
	if !theirs {
		a.set.SyncDir, a.set.SyncAt, a.syncer.sum = o.dir, time.Time{}, [32]byte{}
		a.updateSyncWatch()
		a.pushSync()
		return
	}
	if err := a.replaceSetup(o.b, o.s); err != nil {
		a.syncer.err = err.Error()
		return
	}
	a.synced(o.dir, o.b.Saved)
}

// synced keeps that the setup here is the bundle dir holds, saved at, which
// a push then leaves alone.
func (a *application) synced(dir string, at time.Time) {
	a.set.SyncDir, a.set.SyncAt, a.syncer.err = dir, at, ""
	a.updateSyncWatch()
	_, a.syncer.sum, _ = a.bundle(at)
	a.save()
}

func (a *application) stopSync() {
	a.set.SyncDir, a.set.SyncAt = "", time.Time{}
	a.updateSyncWatch()
	a.syncer.err, a.syncer.offer, a.syncer.sum, a.syncer.mod = "", nil, [32]byte{}, time.Time{}
	a.save()
}

// pushSoon pushes the setup syncDelay after it changed.
func (a *application) pushSoon() {
	if a.set.SyncDir == "" || a.syncer.pending {
		return
	}
	a.syncer.pending = true
	a.spawn(func() {
		time.Sleep(syncDelay)
		a.post(func() {
			a.syncer.pending = false
			a.pushSync()
		})
	})
}

// pushSync writes the setup to the sync folder, unless the folder has it.
func (a *application) pushSync() {
	if a.set.SyncDir == "" {
		return
	}
	now := time.Now().UTC()
	data, sum, err := a.bundle(now)
	if err == nil && sum == a.syncer.sum {
		return
	}
	if err == nil {
		err = writeAtomic(filepath.Join(a.set.SyncDir, bundleFile), data)
	}
	if err != nil {
		a.syncer.err = lang.F("同步文件夹写不进去：%s", err)
		return
	}
	a.syncer.err, a.syncer.sum, a.set.SyncAt = "", sum, now
	saveSettings(a.file, a.current()) // not save, which would push again
}

// watchSync looks at the sync folder every syncEvery while DelaTrader runs.
func (a *application) watchSync() {
	a.syncer.watching = true
	a.updateSyncWatch()
}

func (a *application) updateSyncWatch() {
	s := &a.syncer
	if !s.watching {
		return
	}
	dir := a.set.SyncDir
	if s.folder != nil && s.folder.dir != dir {
		close(s.folder.stop)
		s.folder = nil
		s.mod = time.Time{}
	}
	if dir == "" {
		return
	}
	mod := s.mod
	if s.folder != nil {
		s.folder.mod.Store(&mod)
		return
	}
	folder := &syncFolder{dir: dir, stop: make(chan struct{})}
	folder.mod.Store(&mod)
	s.folder = folder
	go func() {
		t := time.NewTicker(syncEvery)
		defer t.Stop()
		path := syncBundlePath(dir)
		for {
			select {
			case <-folder.stop:
				return
			case <-t.C:
				if info, err := os.Stat(path); err == nil && info.ModTime().Equal(*folder.mod.Load()) {
					continue
				}
				a.post(func() {
					if s.folder == folder {
						a.pullSync()
					}
				})
			}
		}
	}()
}

// pullSync reads the sync folder's bundle, away from the window, once it
// changed, and takes it when another machine wrote it since this one last
// synced; while the user is in the middle of something, it waits for the
// next look. A bundle gone from the folder is written again.
func (a *application) pullSync() {
	dir, seen := a.set.SyncDir, a.syncer.mod
	if dir == "" || a.syncer.reading {
		return
	}
	a.syncer.reading = true
	a.spawn(func() {
		path := syncBundlePath(dir)
		var data []byte
		info, err := os.Stat(path)
		if err == nil && !info.ModTime().Equal(seen) {
			data, err = os.ReadFile(path)
		}
		a.post(func() {
			a.syncer.reading = false
			switch {
			case dir != a.set.SyncDir:
			case errors.Is(err, fs.ErrNotExist):
				a.syncer.sum = [32]byte{}
				a.pushSync()
			case err != nil:
				a.syncer.err = lang.F("同步文件夹读不出来：%s", err)
			case data != nil:
				a.takeSynced(dir, info.ModTime(), data)
			}
		})
	})
}

// takeSynced takes data, the bundle dir holds as of mod, if the user is
// free and another machine wrote it: it is not the one this machine last
// wrote or took, whatever the machines' clocks say. The one it last had,
// it gets what changed here since, as when the folder could not be written.
func (a *application) takeSynced(dir string, mod time.Time, data []byte) {
	defer a.updateSyncWatch()
	b, s, err := parseBundle(data)
	if err != nil {
		a.syncer.err, a.syncer.mod = lang.F("文件夹里的 %s 读不出来：%s", bundleFile, err), mod
		return
	}
	if b.Saved.Equal(a.set.SyncAt) {
		a.syncer.mod = mod
		a.pushSync()
		return
	}
	if a.modalOpen() || a.drag != dragNone || a.creating != nil {
		return
	}
	if err := a.takeBundle(b, s); err != nil {
		a.syncer.err = err.Error()
		return
	}
	a.syncer.mod = mod
	a.synced(dir, b.Saved)
}
