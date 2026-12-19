package trading

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
)

type storedConfig struct {
	ID, Name                   string
	Default                    bool
	Exchange                   Exchange
	Market                     Market
	AccountMode                string
	AccountID                  string
	Gateway                    string
	APIKey, Secret, Passphrase string
	Demo                       bool
}

func LoadConfigs(path string) ([]Config, error) {
	info, e := os.Lstat(path)
	if errors.Is(e, os.ErrNotExist) {
		return nil, nil
	}
	if e != nil {
		return nil, errors.New("Cannot read exchange credentials")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("Exchange credentials must be a regular file")
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return nil, errors.New("Cannot read exchange credentials")
	}
	if len(b) > 1024*1024 {
		return nil, errors.New("Exchange credentials file is too large")
	}
	var records []storedConfig
	if json.Unmarshal(b, &records) != nil {
		return nil, errors.New("Invalid exchange credentials file")
	}
	var out []Config
	for _, r := range records {
		cfg := Config{ID: r.ID, Name: r.Name, Default: r.Default, Exchange: r.Exchange, Market: r.Market, AccountMode: r.AccountMode, AccountID: r.AccountID, Gateway: r.Gateway, APIKey: r.APIKey, Secret: r.Secret, Passphrase: r.Passphrase, Demo: r.Demo}
		if e := cfg.Validate(); e != nil {
			return nil, e
		}
		out = append(out, cfg)
	}
	if e := validateProfiles(out); e != nil {
		return nil, e
	}
	return out, nil
}

func validateProfiles(configs []Config) error {
	seen := map[string]bool{}
	defaults := 0
	for _, c := range configs {
		id := ProfileID(c)
		if seen[id] {
			return errors.New("Duplicate exchange account")
		}
		seen[id] = true
		if c.Default {
			defaults++
		}
		if len(c.ID) > 128 || len(c.Name) > 120 {
			return errors.New("Exchange account name or ID is too long")
		}
	}
	if defaults > 1 {
		return errors.New("Only one default exchange account is allowed")
	}
	return nil
}

// SaveConfigs atomically replaces a private credential file. Use a dedicated directory outside settings sync.
func SaveConfigs(path string, configs []Config) error {
	var records []storedConfig
	if e := validateProfiles(configs); e != nil {
		return e
	}
	for _, c := range configs {
		if e := c.Validate(); e != nil {
			return e
		}
		records = append(records, storedConfig{ID: c.ID, Name: c.Name, Default: c.Default, Exchange: c.Exchange, Market: c.Market, AccountMode: c.AccountMode, AccountID: c.AccountID, Gateway: c.Gateway, APIKey: c.APIKey, Secret: c.Secret, Passphrase: c.Passphrase, Demo: c.Demo})
	}
	b, e := json.MarshalIndent(records, "", "  ")
	if e != nil {
		return e
	}
	dir := filepath.Dir(path)
	if e = os.MkdirAll(dir, 0o700); e != nil {
		return errors.New("Cannot create exchange credentials directory")
	}
	info, e := os.Lstat(dir)
	if e != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return errors.New("Exchange credentials directory must be a real directory")
	}
	if e = os.Chmod(dir, 0o700); e != nil {
		return e
	}
	if info, e = os.Lstat(path); e == nil && !info.Mode().IsRegular() {
		return errors.New("Exchange credentials must be a regular file")
	}
	f, e := os.CreateTemp(dir, ".accounts-*")
	if e != nil {
		return e
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if e = f.Chmod(0o600); e == nil {
		_, e = f.Write(b)
	}
	if e == nil {
		e = f.Sync()
	}
	closeErr := f.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		return errors.New("Cannot save exchange credentials")
	}
	if e = os.Rename(tmp, path); e != nil {
		return errors.New("Cannot replace exchange credentials")
	}
	return nil
}
