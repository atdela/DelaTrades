package trading

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
)

// ProfileID keeps old credential files addressable until their next save.
func ProfileID(c Config) string {
	if c.ID != "" {
		return c.ID
	}
	mode := c.AccountMode
	if c.Exchange == Bitget && mode == "" {
		mode = "classic"
	}
	if c.Exchange == Exness && c.AccountID != "" {
		return fmt.Sprintf("legacy-exness-%s-%s-%t-%s", c.Market, mode, c.Demo, c.AccountID)
	}
	return fmt.Sprintf("legacy-%s-%s-%s-%t", c.Exchange, c.Market, mode, c.Demo)
}

func NewProfileID() (string, error) {
	b := make([]byte, 12)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "account-" + hex.EncodeToString(b), nil
}

// DefaultConfig never guesses between multiple saved accounts.
func DefaultConfig(configs []Config) (Config, bool) {
	var chosen Config
	count := 0
	for _, c := range configs {
		if c.Default {
			chosen, count = c, count+1
		}
	}
	if count == 1 {
		return chosen, true
	}
	if count == 0 && len(configs) == 1 {
		return configs[0], true
	}
	return Config{}, false
}
