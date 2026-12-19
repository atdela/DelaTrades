package trading

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Exness is a signed Trading API client for one Exness account. The API key
// and the 128-character hex Ed25519 private key are the user's; the account
// ID selects the account. The Gateway is used only to discover the account's
// Access Point, and every other request goes to that Access Point.
//
// Exness is a single multi-symbol account: balances are in the account
// currency, positions are lots, and market orders carry no price.

const exnessGateway = "https://api.exness.com"

type exnessSigner struct {
	apiKey, secret string
}

func (h exnessSigner) sign(method, path string, body []byte, idempotency string) (http.Header, error) {
	timestamp := time.Now().UnixMilli()
	payload, err := json.Marshal(struct {
		APIKey         string `json:"api_key"`
		IdempotencyKey string `json:"idempotency_key"`
		Timestamp      int64  `json:"timestamp"`
		SignVersion    int    `json:"sign_version"`
		Method         string `json:"method"`
		Path           string `json:"path"`
		BodyHash       string `json:"body_hash"`
	}{h.apiKey, idempotency, timestamp, 1, method, path, base64.RawURLEncoding.EncodeToString(sha256Sum(body))})
	if err != nil {
		return nil, err
	}
	seed, err := exnessPrivateKey(h.secret)
	if err != nil {
		return nil, err
	}
	private := ed25519.NewKeyFromSeed(seed)
	sig := ed25519.Sign(private, payload)
	header := http.Header{}
	header.Set("EXN-API-KEY", h.apiKey)
	header.Set("EXN-IDEMPOTENCY-KEY", idempotency)
	header.Set("EXN-TIMESTAMP", strconv.FormatInt(timestamp, 10))
	header.Set("EXN-SIGN-VERSION", "1")
	header.Set("EXN-DATA", base64.RawURLEncoding.EncodeToString(payload))
	header.Set("EXN-SIGN", base64.RawURLEncoding.EncodeToString(sig))
	return header, nil
}

func sha256Sum(b []byte) []byte {
	sum := sha256.Sum256(b)
	return sum[:]
}

func exnessPrivateKey(secret string) ([]byte, error) {
	key := strings.TrimSpace(secret)
	if key == "" {
		return nil, errors.New("exness: no private key")
	}
	if strings.HasPrefix(key, "-----BEGIN") {
		block, err := pemDecode(key)
		if err != nil || len(block.Bytes) < 32 {
			return nil, errors.New("exness: private key is not an Ed25519 key")
		}
		return block.Bytes[len(block.Bytes)-32:], nil
	}
	raw, err := hex.DecodeString(key)
	if err != nil || len(raw) != 64 {
		return nil, errors.New("exness: private key must be 128 hex characters or an Ed25519 PEM")
	}
	return raw[:32], nil
}

func pemDecode(pem string) (*pemBlock, error) {
	const head, tail = "-----BEGIN PRIVATE KEY-----", "-----END PRIVATE KEY-----"
	i := strings.Index(pem, head)
	if i < 0 {
		return nil, errors.New("exness: no PEM header")
	}
	i += len(head)
	j := strings.Index(pem[i:], tail)
	if j < 0 {
		return nil, errors.New("exness: no PEM footer")
	}
	raw := strings.NewReplacer("\r", "", "\n", "", " ", "").Replace(pem[i : i+j])
	data, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return nil, err
	}
	return &pemBlock{Bytes: data}, nil
}

type pemBlock struct{ Bytes []byte }

type exnessClient struct {
	cfg   Config
	http  *http.Client
	mu    sync.Mutex
	point string
	acc   *exnessAccount
}

type exnessAccount struct {
	Currency string `json:"currency"`
	Leverage string `json:"leverage"`
}

type exnessAccountState struct {
	Balance    string `json:"balance"`
	Equity     string `json:"equity"`
	UsedMargin string `json:"used_margin"`
}

type exnessOrder struct {
	OrderID         string `json:"order_id"`
	PositionID      string `json:"position_id"`
	OrderType       string `json:"order_type"`
	State           string `json:"state"`
	Direction       string `json:"direction"`
	Instrument      string `json:"instrument"`
	Price           string `json:"price"`
	StopLossPrice   string `json:"stop_loss_price"`
	TakeProfitPrice string `json:"take_profit_price"`
	CreateTime      string `json:"create_time"`
	Volume          string `json:"volume"`
}

type exnessProfitAmount struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

type exnessPosition struct {
	PositionID string              `json:"position_id"`
	Direction  string              `json:"direction"`
	Instrument string              `json:"instrument"`
	Volume     string              `json:"volume"`
	OpenPrice  string              `json:"open_price"`
	State      string              `json:"state"`
	MarginRate string              `json:"margin_rate"`
	CreateTime string              `json:"create_time"`
	Commission string              `json:"commission"`
	Swap       string              `json:"swap"`
	Profit     *exnessProfitAmount `json:"profit"`
}

type exnessSnapshot struct {
	Orders       []exnessOrder      `json:"orders"`
	Positions    []exnessPosition   `json:"positions"`
	AccountState exnessAccountState `json:"account_state"`
}

type exnessAck struct {
	OperationID string `json:"operation_id"`
	Status      string `json:"status"`
}

type exnessHistory struct {
	Items []struct {
		Order exnessOrder `json:"order"`
	} `json:"items"`
	NextCursor string `json:"next_cursor"`
	HasMore    bool   `json:"has_more"`
}

type exnessOperation struct {
	Status string `json:"status"`
}

type exnessError struct {
	Status int
	Code   string
	Msg    string
}

func (e *exnessError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("exness HTTP %d %s: %s", e.Status, e.Code, e.Msg)
	}
	return fmt.Sprintf("exness HTTP %d: %s", e.Status, e.Msg)
}

func newExnessError(status int, body []byte) error {
	var r struct {
		Code         json.RawMessage `json:"code"`
		ErrorCode    json.RawMessage `json:"error_code"`
		ErrorMessage string          `json:"error_message"`
		Message      string          `json:"message"`
	}
	_ = json.Unmarshal(body, &r)
	code := ""
	if len(r.Code) > 0 {
		_ = json.Unmarshal(r.Code, &code)
	}
	if code == "" && len(r.ErrorCode) > 0 {
		_ = json.Unmarshal(r.ErrorCode, &code)
	}
	msg := r.ErrorMessage
	if msg == "" {
		msg = r.Message
	}
	if msg == "" {
		msg = strings.TrimSpace(string(body))
		if len(msg) > 300 {
			msg = msg[:300]
		}
	}
	return &exnessError{Status: status, Code: code, Msg: msg}
}

func newExnessClient(cfg Config, h *http.Client) *exnessClient {
	if h == nil {
		h = &http.Client{Timeout: 20 * time.Second}
	}
	copy := *h
	if copy.Timeout == 0 {
		copy.Timeout = 20 * time.Second
	}
	return &exnessClient{cfg: cfg, http: &copy}
}

func (c *Client) exnessClient() *exnessClient {
	if c.exness == nil {
		c.exness = newExnessClient(c.cfg, c.http)
	}
	return c.exness
}

// accessPoint resolves and caches the account's Access Point.
func (x *exnessClient) accessPoint(ctx context.Context) (string, error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.point != "" {
		return x.point, nil
	}
	path := "/v1/trading/access-point?account_id=" + url.PathEscape(x.cfg.AccountID)
	body, err := x.do(ctx, http.MethodGet, path, nil, nil, "")
	if err != nil {
		return "", err
	}
	var r struct {
		AccessPoint string `json:"access_point"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return "", err
	}
	if strings.TrimSpace(r.AccessPoint) == "" {
		return "", errors.New("exness: response has no access_point")
	}
	x.point = r.AccessPoint
	return x.point, nil
}

// ensurePoint resolves the account's Access Point before the first signed
// call. Discovery itself uses the Gateway directly, so this must not be called
// from the low-level do path.
func (x *exnessClient) ensurePoint(ctx context.Context) error {
	if x.point != "" {
		return nil
	}
	_, err := x.accessPoint(ctx)
	return err
}

// do signs and sends one request to the Access Point. Writes use the
// idempotency key and may answer 202 with an operation ID.
func (x *exnessClient) do(ctx context.Context, method, path string, q url.Values, in any, idempotency string) ([]byte, error) {
	if q != nil {
		path += "?" + q.Encode()
	}
	var raw []byte
	if in != nil {
		var err error
		raw, err = json.Marshal(in)
		if err != nil {
			return nil, err
		}
	}
	host := x.point
	if host == "" {
		if x.cfg.Gateway != "" {
			host = x.cfg.Gateway
		} else {
			host = exnessGateway
		}
	}
	const maxAttempts = 3
	var lastErr error
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		h, err := (exnessSigner{apiKey: x.cfg.APIKey, secret: x.cfg.Secret}).sign(method, path, raw, idempotency)
		if err != nil {
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, method, host+path, bytes.NewReader(raw))
		if err != nil {
			return nil, err
		}
		for k, vs := range h {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		if in != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := x.http.Do(req)
		if err != nil {
			lastErr = fmt.Errorf("exness %s %s: %w", method, path, err)
			if attempt == maxAttempts {
				return nil, lastErr
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(1<<(attempt-1)) * time.Second):
			}
			continue
		}
		b, readErr := io.ReadAll(io.LimitReader(res.Body, 4<<20))
		res.Body.Close()
		if readErr != nil {
			lastErr = readErr
			if attempt == maxAttempts {
				return nil, lastErr
			}
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Duration(1<<(attempt-1)) * time.Second):
			}
			continue
		}
		if res.StatusCode >= 200 && res.StatusCode < 300 {
			if len(bytes.TrimSpace(b)) == 0 {
				return []byte("null"), nil
			}
			var out any
			dec := json.NewDecoder(bytes.NewReader(b))
			dec.UseNumber()
			if err := dec.Decode(&out); err != nil {
				return nil, fmt.Errorf("exness invalid JSON: %w", err)
			}
			return b, nil
		}
		lastErr = newExnessError(res.StatusCode, b)
		retryable := res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500
		if !retryable || attempt == maxAttempts {
			return nil, lastErr
		}
		wait := time.Duration(1<<(attempt-1)) * time.Second
		if retryAfter := res.Header.Get("Retry-After"); retryAfter != "" {
			if secs, err := strconv.Atoi(retryAfter); err == nil && secs > 0 {
				wait = time.Duration(secs) * time.Second
				if wait > 5*time.Second {
					wait = 5 * time.Second
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
	return nil, lastErr
}

func (x *exnessClient) account(ctx context.Context) (*exnessAccount, error) {
	if err := x.ensurePoint(ctx); err != nil {
		return nil, err
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.acc != nil {
		return x.acc, nil
	}
	body, err := x.do(ctx, http.MethodGet, "/v1/configuration/accounts/"+url.PathEscape(x.cfg.AccountID)+"/account", nil, nil, "")
	if err != nil {
		return nil, err
	}
	var r struct {
		Settings struct {
			Currency string `json:"currency"`
			Leverage string `json:"leverage"`
		} `json:"settings"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, err
	}
	x.acc = &exnessAccount{Currency: r.Settings.Currency, Leverage: r.Settings.Leverage}
	return x.acc, nil
}

func (x *exnessClient) snapshot(ctx context.Context) (*exnessSnapshot, error) {
	if err := x.ensurePoint(ctx); err != nil {
		return nil, err
	}
	body, err := x.do(ctx, http.MethodGet, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/snapshot", nil, nil, "")
	if err != nil {
		return nil, err
	}
	var s exnessSnapshot
	if err := json.Unmarshal(body, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

func (x *exnessClient) balances(ctx context.Context) ([]Balance, error) {
	a, err := x.account(ctx)
	if err != nil {
		return nil, err
	}
	s, err := x.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	asset := a.Currency
	if asset == "" {
		asset = "USD"
	}
	return []Balance{{Asset: asset, Free: s.AccountState.Balance, Locked: s.AccountState.UsedMargin, Total: s.AccountState.Equity}}, nil
}

func exnessStatus(state string) string {
	switch state {
	case "filled":
		return "filled"
	case "cancelled":
		return "cancelled"
	case "rejected":
		return "rejected"
	default:
		return "open"
	}
}

func exnessType(o exnessOrder) string {
	switch o.OrderType {
	case "market", "limit", "stop", "sltp":
	default:
		return o.OrderType
	}
	if o.OrderType == "sltp" {
		if o.StopLossPrice != "" && o.TakeProfitPrice == "" {
			return "stop_loss"
		}
		if o.TakeProfitPrice != "" && o.StopLossPrice == "" {
			return "take_profit"
		}
		return "stop_loss"
	}
	return o.OrderType
}

func toExnessOrder(o exnessOrder, id string) Order {
	typ := exnessType(o)
	price := o.Price
	if typ == "stop_loss" {
		price = o.StopLossPrice
	} else if typ == "take_profit" {
		price = o.TakeProfitPrice
	}
	return Order{
		ID: id, Symbol: o.Instrument, Side: o.Direction, Type: typ,
		Amount: o.Volume, Price: price, Status: exnessStatus(o.State),
		Time: o.CreateTime, StopLoss: o.StopLossPrice, TakeProfit: o.TakeProfitPrice,
	}
}

func (x *exnessClient) orders(ctx context.Context, symbol string, history bool) ([]Order, error) {
	if !history {
		s, err := x.snapshot(ctx)
		if err != nil {
			return nil, err
		}
		out := make([]Order, 0, len(s.Orders))
		for _, o := range s.Orders {
			if symbol != "" && o.Instrument != symbol {
				continue
			}
			out = append(out, toExnessOrder(o, o.OrderID))
		}
		return out, nil
	}
	// The history endpoint requires a from timestamp and does not take an
	// instrument filter; fetch a bounded window and filter locally.
	toStart := time.Now().UTC()
	for toStart.Month() != time.January || toStart.Day() != 1 || toStart.Year() != 2000 { // no-op; keep the block simple
		break
	}
	start := time.Date(toStart.Year(), toStart.Month(), toStart.Day(), 0, 0, 0, 0, time.UTC)
	q := url.Values{
		"limit": {"200"},
		"from":  {start.Format(time.RFC3339Nano)},
	}
	var out []Order
	seen := map[string]bool{}
	for page := 0; page < 10; page++ {
		body, err := x.do(ctx, http.MethodGet, "/v1/history/accounts/"+url.PathEscape(x.cfg.AccountID)+"/orders", q, nil, "")
		if err != nil {
			return nil, err
		}
		var h exnessHistory
		if err := json.Unmarshal(body, &h); err != nil {
			return nil, err
		}
		for _, it := range h.Items {
			o := toExnessOrder(it.Order, it.Order.OrderID)
			if symbol != "" && o.Symbol != symbol {
				continue
			}
			if seen[o.ID] {
				continue
			}
			seen[o.ID] = true
			out = append(out, o)
		}
		if h.NextCursor == "" || !h.HasMore {
			break
		}
		q = url.Values{"limit": {"200"}, "cursor": {h.NextCursor}}
	}
	return out, nil
}

func (x *exnessClient) positions(ctx context.Context, symbol string) ([]Position, error) {
	s, err := x.snapshot(ctx)
	if err != nil {
		return nil, err
	}
	a, err := x.account(ctx)
	if err != nil {
		return nil, err
	}
	lev := 0.0
	if v, err := strconv.ParseFloat(a.Leverage, 64); err == nil {
		lev = v
	}
	out := make([]Position, 0, len(s.Positions))
	for _, p := range s.Positions {
		if p.State != "open" {
			continue
		}
		if symbol != "" && p.Instrument != symbol {
			continue
		}
		side := "long"
		if p.Direction == "sell" {
			side = "short"
		}
		unrealized := ""
		if p.Profit != nil {
			unrealized = p.Profit.Amount
		}
		out = append(out, Position{
			ID: p.PositionID, Symbol: p.Instrument, Side: side, Amount: p.Volume,
			EntryPrice: p.OpenPrice, MarkPrice: "", UnrealizedPnL: unrealized,
			MarginMode: "", PositionSide: "net", Leverage: strconv.FormatFloat(lev, 'f', -1, 64),
			LiquidationPrice: "",
		})
	}
	return out, nil
}

func (x *exnessClient) place(ctx context.Context, r OrderRequest) (Order, error) {
	if err := x.ensurePoint(ctx); err != nil {
		return Order{}, err
	}
	idem := r.ClientID
	if idem == "" {
		id, err := clientID()
		if err != nil {
			return Order{}, err
		}
		idem = id
	}
	body := map[string]any{"instrument": r.Symbol, "side": r.Side, "volume": r.Amount}
	if r.Type != "market" {
		body["type"] = r.Type
		body["price"] = r.Price
	}
	var bodyOut []byte
	var err error
	if r.Type == "market" {
		bodyOut, err = x.do(ctx, http.MethodPost, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/positions", nil, body, idem)
	} else {
		bodyOut, err = x.do(ctx, http.MethodPost, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/orders", nil, body, idem)
	}
	if err != nil {
		return Order{}, err
	}
	var ack exnessAck
	if err := json.Unmarshal(bodyOut, &ack); err != nil {
		return Order{}, err
	}
	return Order{
		ID: ack.OperationID, ClientID: idem, Symbol: r.Symbol, Side: r.Side, Type: r.Type,
		Amount: r.Amount, Price: r.Price, Status: "pending", Time: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (x *exnessClient) close(ctx context.Context, p Position) (Order, error) {
	if err := x.ensurePoint(ctx); err != nil {
		return Order{}, err
	}
	positionID := p.ID
	if positionID == "" {
		ps, err := x.positions(ctx, p.Symbol)
		if err != nil {
			return Order{}, err
		}
		for _, q := range ps {
			if q.Symbol == p.Symbol && q.Side == p.Side && q.Amount == p.Amount {
				positionID = q.ID
				break
			}
		}
	}
	if positionID == "" {
		return Order{}, errors.New("exness: position not found")
	}
	q := url.Values{"volume": {p.Amount}}
	idem, err := clientID()
	if err != nil {
		return Order{}, err
	}
	if _, err := x.do(ctx, http.MethodDelete, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/positions/"+url.PathEscape(positionID), q, nil, idem); err != nil {
		return Order{}, err
	}
	side := "sell"
	if p.Side == "short" {
		side = "buy"
	}
	return Order{ID: positionID, Symbol: p.Symbol, Side: side, Type: "market", Amount: p.Amount, Status: "filled", Time: time.Now().UTC().Format(time.RFC3339)}, nil
}

func (x *exnessClient) protect(ctx context.Context, p Position, price, kind, id string) (Order, error) {
	if err := x.ensurePoint(ctx); err != nil {
		return Order{}, err
	}
	positionID := p.ID
	if positionID == "" {
		ps, err := x.positions(ctx, p.Symbol)
		if err != nil {
			return Order{}, err
		}
		for _, q := range ps {
			if q.Symbol == p.Symbol && q.Side == p.Side && q.Amount == p.Amount {
				positionID = q.ID
				break
			}
		}
	}
	if positionID == "" {
		return Order{}, errors.New("exness: position not found")
	}
	body := map[string]any{"position_id": positionID, "type": "sltp"}
	if kind == "take_profit" {
		body["take_profit_price"] = price
	} else {
		body["stop_loss_price"] = price
	}
	bodyOut, err := x.do(ctx, http.MethodPost, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/orders", nil, body, id)
	if err != nil {
		return Order{}, err
	}
	var ack exnessAck
	if err := json.Unmarshal(bodyOut, &ack); err != nil {
		return Order{}, err
	}
	// The SLTP order exists only after the ACK finalizes; a short poll avoids
	// returning an operation ID where the UI expects an order ID.
	for i := 0; i < 20; i++ {
		select {
		case <-ctx.Done():
			return Order{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		sv, err := x.do(ctx, http.MethodGet, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/operations/"+url.PathEscape(ack.OperationID), nil, nil, "")
		if err != nil {
			continue
		}
		var st exnessOperation
		if json.Unmarshal(sv, &st) != nil {
			continue
		}
		if st.Status != "confirmed" && st.Status != "rejected" && st.Status != "failed" {
			continue
		}
		s, err := x.snapshot(ctx)
		if err != nil {
			return Order{}, err
		}
		for _, o := range s.Orders {
			if o.PositionID != positionID {
				continue
			}
			if kind == "take_profit" && o.TakeProfitPrice != price {
				continue
			}
			if kind == "stop_loss" && o.StopLossPrice != price {
				continue
			}
			return toExnessOrder(o, o.OrderID), nil
		}
		if st.Status == "rejected" || st.Status == "failed" {
			return Order{}, fmt.Errorf("exness protection %s was %s", kind, st.Status)
		}
	}
	return Order{ID: ack.OperationID, ClientID: id, Symbol: p.Symbol, Side: p.Side, Type: kind, Amount: p.Amount, Price: price, Status: "pending", Time: time.Now().UTC().Format(time.RFC3339)}, nil
}

// protectBoth attaches a stop loss and take profit in one Exness SLTP order.
// Exness rejected a take-profit-only SLTP order on the demo account, while a
// combined order is accepted, so the two-leg protection path uses one order.
func (x *exnessClient) protectBoth(ctx context.Context, p Position, stopLoss, takeProfit, id string) (Order, error) {
	if err := x.ensurePoint(ctx); err != nil {
		return Order{}, err
	}
	positionID := p.ID
	if positionID == "" {
		ps, err := x.positions(ctx, p.Symbol)
		if err != nil {
			return Order{}, err
		}
		for _, q := range ps {
			if q.Symbol == p.Symbol && q.Side == p.Side && q.Amount == p.Amount {
				positionID = q.ID
				break
			}
		}
	}
	if positionID == "" {
		return Order{}, errors.New("exness: position not found")
	}
	if id == "" {
		var err error
		id, err = clientID()
		if err != nil {
			return Order{}, err
		}
	}
	body := map[string]any{
		"position_id":       positionID,
		"type":              "sltp",
		"stop_loss_price":   stopLoss,
		"take_profit_price": takeProfit,
	}
	bodyOut, err := x.do(ctx, http.MethodPost, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/orders", nil, body, id)
	if err != nil {
		return Order{}, err
	}
	var ack exnessAck
	if err := json.Unmarshal(bodyOut, &ack); err != nil {
		return Order{}, err
	}
	for i := 0; i < 20; i++ {
		select {
		case <-ctx.Done():
			return Order{}, ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
		sv, err := x.do(ctx, http.MethodGet, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/operations/"+url.PathEscape(ack.OperationID), nil, nil, "")
		if err != nil {
			continue
		}
		var st exnessOperation
		if json.Unmarshal(sv, &st) != nil {
			continue
		}
		if st.Status != "confirmed" && st.Status != "rejected" && st.Status != "failed" {
			continue
		}
		s, err := x.snapshot(ctx)
		if err != nil {
			return Order{}, err
		}
		for _, o := range s.Orders {
			if o.PositionID != positionID || o.StopLossPrice != stopLoss || o.TakeProfitPrice != takeProfit {
				continue
			}
			return Order{
				ID: o.OrderID, Symbol: o.Instrument, Side: p.Side, Type: "sltp",
				Amount: o.Volume, StopLoss: o.StopLossPrice, TakeProfit: o.TakeProfitPrice,
				Status: exnessStatus(o.State), Time: o.CreateTime,
			}, nil
		}
		if st.Status == "rejected" || st.Status == "failed" {
			return Order{}, fmt.Errorf("exness combined protection was %s", st.Status)
		}
	}
	return Order{
		ID: ack.OperationID, ClientID: id, Symbol: p.Symbol, Side: p.Side, Type: "sltp",
		Amount: p.Amount, StopLoss: stopLoss, TakeProfit: takeProfit, Status: "pending",
		Time: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

func (x *exnessClient) cancel(ctx context.Context, o Order) error {
	if err := x.ensurePoint(ctx); err != nil {
		return err
	}
	id := o.ID
	if id == "" {
		id = o.ClientID
	}
	if id == "" {
		return errors.New("exness: order ID is required")
	}
	_, err := x.do(ctx, http.MethodDelete, "/v1/trading/accounts/"+url.PathEscape(x.cfg.AccountID)+"/orders/"+url.PathEscape(id), nil, nil, "")
	return err
}

func (x *exnessClient) leverages(ctx context.Context, symbol string) ([]LeverageSetting, error) {
	if err := x.ensurePoint(ctx); err != nil {
		return nil, err
	}
	a, err := x.account(ctx)
	if err != nil {
		return nil, err
	}
	lev := 0.0
	if v, err := strconv.ParseFloat(a.Leverage, 64); err == nil {
		lev = v
	}
	if lev <= 0 {
		return nil, nil
	}
	return []LeverageSetting{{Symbol: symbol, MarginMode: "", PositionSide: "net", Value: lev}}, nil
}

func (x *exnessClient) markPrice(ctx context.Context, symbol string) (string, error) {
	if err := x.ensurePoint(ctx); err != nil {
		return "", err
	}
	q := url.Values{
		"instrument": {symbol},
		"price_type": {"bid"},
		"timeframe":  {"M1"},
		"from":       {time.Now().UTC().Add(-24 * time.Hour).Format(time.RFC3339Nano)},
		"count":      {"1"},
	}
	body, err := x.do(ctx, http.MethodGet, "/v1/market-data/accounts/"+url.PathEscape(x.cfg.AccountID)+"/candles", q, nil, "")
	if err != nil {
		return "", err
	}
	type ohlc struct {
		Open  float64 `json:"open"`
		High  float64 `json:"high"`
		Low   float64 `json:"low"`
		Close float64 `json:"close"`
	}
	var r struct {
		Candles []struct {
			Bid   *ohlc   `json:"bid"`
			Ask   *ohlc   `json:"ask"`
			Close float64 `json:"close"`
		} `json:"candles"`
	}
	if err := json.Unmarshal(body, &r); err != nil || len(r.Candles) == 0 {
		return "", errors.New("exness: no candle mark price")
	}
	last := r.Candles[len(r.Candles)-1]
	price := last.Close
	if last.Bid != nil && last.Bid.Close > 0 {
		price = last.Bid.Close
	} else if last.Ask != nil && last.Ask.Close > 0 {
		price = last.Ask.Close
	}
	if !(price > 0) {
		return "", errors.New("exness: no candle mark price")
	}
	return strconv.FormatFloat(price, 'f', -1, 64), nil
}
