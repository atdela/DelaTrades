package trading

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// MarkPrice reads the public Binance perpetual mark used by deferred entry protection.
// It follows this client's live/demo host and sends no private authentication headers.
func (c *Client) MarkPrice(ctx context.Context, symbol string) (string, error) {
	if c.cfg.Exchange == Exness {
		return c.exnessClient().markPrice(ctx, symbol)
	}
	if c.cfg.Exchange != Binance || c.cfg.Market != Perpetual {
		return "", errors.New("Public mark preflight requires a Binance perpetual account")
	}
	if e := c.validateSymbol(symbol); e != nil {
		return "", e
	}
	r, e := http.NewRequestWithContext(ctx, "GET", c.host+"/fapi/v1/premiumIndex?"+values("symbol", symbol).Encode(), nil)
	if e != nil {
		return "", errors.New("Could not construct mark price request")
	}
	resp, e := c.http.Do(r)
	if e != nil {
		return "", errors.New("Could not verify the Binance mark price; no entry was submitted")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", errors.New("Binance mark price request was rejected; no entry was submitted")
	}
	b, e := io.ReadAll(io.LimitReader(resp.Body, 1024*1024+1))
	if e != nil || len(b) > 1024*1024 {
		return "", errors.New("Invalid Binance mark price response")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var row map[string]any
	if d.Decode(&row) != nil {
		return "", errors.New("Invalid Binance mark price response")
	}
	var extra any
	if d.Decode(&extra) != io.EOF || str(row, "symbol") != symbol || !positive(str(row, "markPrice")) {
		return "", errors.New("Invalid Binance mark price response")
	}
	return str(row, "markPrice"), nil
}
