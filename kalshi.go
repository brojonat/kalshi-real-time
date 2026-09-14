package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	restBase = "https://external-api.kalshi.com/trade-api/v2"
	wsURL    = "wss://external-api-ws.kalshi.com/trade-api/ws/v2"

	// The WebSocket path carries no /v2 after /trade-api, unlike every REST
	// path. Signing the REST-shaped path here yields a 401 that looks exactly
	// like a bad key.
	wsSignPath = "/trade-api/ws/v2"

	// How long to hold one WebSocket before reconnecting for fresh snapshots.
	resyncInterval = 15 * time.Minute
)

// Event is anything the ingest publishes onto the bus. Each carries the market
// it concerns; the renderer type-switches to decide what to do with it.
type Event interface{ Market() string }

// BookSnapshot is a complete order book, sent on subscribe and on resync.
//
// Both fields are *bid* stacks -- Kalshi has no ask side, because selling YES
// at 60c is the same order as buying NO at 40c. See book.go.
type BookSnapshot struct {
	MarketTicker string      `json:"market_ticker"`
	YesLevels    [][2]string `json:"yes_dollars_fp"`
	NoLevels     [][2]string `json:"no_dollars_fp"`
}

func (b BookSnapshot) Market() string { return b.MarketTicker }

// BookDelta is an incremental change to one price level on one side.
type BookDelta struct {
	MarketTicker string `json:"market_ticker"`
	Price        string `json:"price_dollars"`
	Delta        string `json:"delta_fp"`
	Side         string `json:"side"`
}

func (b BookDelta) Market() string { return b.MarketTicker }

// Ticker is one message off the `ticker` channel. Kalshi sends the money
// fields as decimal strings rather than numbers, so they stay strings here and
// are parsed only where a number is actually needed.
type Ticker struct {
	MarketTicker string `json:"market_ticker"`
	Price        string `json:"price_dollars"`
	YesBid       string `json:"yes_bid_dollars"`
	YesAsk       string `json:"yes_ask_dollars"`
	YesBidSize   string `json:"yes_bid_size_fp"`
	YesAskSize   string `json:"yes_ask_size_fp"`
	Volume       string `json:"volume_fp"`
	OpenInterest string `json:"open_interest_fp"`
	DollarVolume int64  `json:"dollar_volume"`
	TsMs         int64  `json:"ts_ms"`
}

func (t Ticker) Market() string { return t.MarketTicker }

// Trade is one execution off the `trade` channel.
//
// This is the only thing on the feed that says who crossed the spread. A quote
// says what the book offered and a candle says a minute's volume; neither can
// tell you that a taker lifted the ask rather than hitting the bid, and that
// is not reconstructable after the fact at any price. Hence the archive.
//
// TakerSide is yes/no, TakerBookSide is which side of the book was consumed,
// and IsBlockTrade marks a negotiated print rather than one that crossed the
// open book -- a block does not carry the same information about urgency and
// wants to be separable at query time.
type Trade struct {
	TradeID          string `json:"trade_id"`
	MarketTicker     string `json:"market_ticker"`
	YesPrice         string `json:"yes_price_dollars"`
	NoPrice          string `json:"no_price_dollars"`
	Count            string `json:"count_fp"`
	TakerSide        string `json:"taker_side"`
	TakerOutcomeSide string `json:"taker_outcome_side"`
	TakerBookSide    string `json:"taker_book_side"`
	IsBlockTrade     bool   `json:"is_block_trade"`
	TsMs             int64  `json:"ts_ms"`
}

func (t Trade) Market() string { return t.MarketTicker }

// Market is the subset of the REST market object this project uses. The
// dashboard needs the first few fields; the rest exist for the archive, where
// the settlement fields are the labels everything else is trained against.
type Market struct {
	Ticker      string `json:"ticker"`
	Title       string `json:"title"`
	YesSubTitle string `json:"yes_sub_title"`
	Volume24h   string `json:"volume_24h_fp"`
	CloseTime   string `json:"close_time"`

	EventTicker    string `json:"event_ticker"`
	StrikeType     string `json:"strike_type"`
	OpenTime       string `json:"open_time"`
	ExpirationTime string `json:"expiration_time"`
	Status         string `json:"status"`

	// Result is "yes" or "no" once settled. ExpirationValue is the realised
	// value of the underlying and is shared by every market in an event, so one
	// number labels a whole strike ladder.
	Result          string `json:"result"`
	ExpirationValue string `json:"expiration_value"`
}

// Client talks to both the REST and WebSocket sides of the Kalshi API.
type Client struct {
	keyID  string
	key    *rsa.PrivateKey
	http   *http.Client
	logger *slog.Logger

	// connected and subscribed report live ingest state, so the archive can
	// record when we were actually watching. This client recycles the socket
	// every 15 minutes by design, and during a reconnect nothing is observed.
	connected  atomic.Bool
	subscribed atomic.Int64
}

// State reports whether the WebSocket is currently up and how many markets it
// is subscribed to.
func (c *Client) State() (bool, int) {
	return c.connected.Load(), int(c.subscribed.Load())
}

// NewClient builds a client from the key ID and a PEM-encoded private key.
//
// The key is passed as bytes rather than a path so that a deployment can supply
// it from a secret in the environment. Shipping it as a file would mean baking
// it into an image or mounting a volume for a single string.
func NewClient(keyID string, pemBytes []byte, logger *slog.Logger) (*Client, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("private key is not PEM encoded")
	}

	// Kalshi hands out PKCS#1 ("BEGIN RSA PRIVATE KEY"), but accept PKCS#8 too
	// so a re-encoded key does not fail mysteriously.
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		any8, err8 := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err8 != nil {
			return nil, fmt.Errorf("parsing private key: %w", err)
		}
		rsaKey, ok := any8.(*rsa.PrivateKey)
		if !ok {
			return nil, fmt.Errorf("private key is %T, want RSA", any8)
		}
		key = rsaKey
	}

	return &Client{
		keyID:  keyID,
		key:    key,
		http:   &http.Client{Timeout: 30 * time.Second},
		logger: logger,
	}, nil
}

// sign builds the three auth headers. The signed message is
// timestamp_ms + METHOD + path, where path excludes host and query string.
func (c *Client) sign(method, path string) (http.Header, error) {
	ts := strconv.FormatInt(time.Now().UnixMilli(), 10)

	digest := crypto.SHA256.New()
	digest.Write([]byte(ts + method + path))

	sig, err := rsa.SignPSS(rand.Reader, c.key, crypto.SHA256, digest.Sum(nil), &rsa.PSSOptions{
		SaltLength: rsa.PSSSaltLengthEqualsHash, // Kalshi requires DIGEST_LENGTH
		Hash:       crypto.SHA256,
	})
	if err != nil {
		return nil, fmt.Errorf("signing request: %w", err)
	}

	h := http.Header{}
	h.Set("KALSHI-ACCESS-KEY", c.keyID)
	h.Set("KALSHI-ACCESS-TIMESTAMP", ts)
	h.Set("KALSHI-ACCESS-SIGNATURE", base64.StdEncoding.EncodeToString(sig))
	return h, nil
}

// Markets returns the open markets in a series, busiest first, capped at limit.
//
// This is what seeds the watchlist at boot. Kalshi's unfiltered /markets feed
// is dominated by generated multivariate combo markets, so a series filter is
// the only practical way to get a coherent set of markets to display.
func (c *Client) Markets(ctx context.Context, series string, limit int) ([]Market, error) {
	path := "/markets"
	headers, err := c.sign(http.MethodGet, "/trade-api/v2"+path)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, restBase+path, nil)
	if err != nil {
		return nil, fmt.Errorf("building markets request: %w", err)
	}
	req.Header = headers
	q := req.URL.Query()
	q.Set("limit", "1000")
	q.Set("status", "open")
	q.Set("series_ticker", series)
	req.URL.RawQuery = q.Encode()

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("listing markets: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("listing markets: HTTP %d", resp.StatusCode)
	}

	var body struct {
		Markets []Market `json:"markets"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, fmt.Errorf("decoding markets: %w", err)
	}

	sort.Slice(body.Markets, func(i, j int) bool {
		return parseFloat(body.Markets[i].Volume24h) > parseFloat(body.Markets[j].Volume24h)
	})
	if len(body.Markets) > limit {
		body.Markets = body.Markets[:limit]
	}
	return body.Markets, nil
}

// SeriesInfo names a series. Individual markets carry only their own question
// ("Will Arthur Fils win the Jodar vs Fils quarterfinal?"), so borrowing one
// market's title to label a whole series reads as a category error. The series
// object carries the real name.
type SeriesInfo struct {
	Ticker   string `json:"ticker"`
	Title    string `json:"title"`
	Category string `json:"category"`
}

// Series fetches one series' name and category.
func (c *Client) Series(ctx context.Context, series string) (SeriesInfo, error) {
	path := "/series/" + series
	headers, err := c.sign(http.MethodGet, "/trade-api/v2"+path)
	if err != nil {
		return SeriesInfo{}, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, restBase+path, nil)
	if err != nil {
		return SeriesInfo{}, fmt.Errorf("building series request: %w", err)
	}
	req.Header = headers

	resp, err := c.http.Do(req)
	if err != nil {
		return SeriesInfo{}, fmt.Errorf("fetching series: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return SeriesInfo{}, fmt.Errorf("fetching series %s: HTTP %d", series, resp.StatusCode)
	}

	var body struct {
		Series SeriesInfo `json:"series"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return SeriesInfo{}, fmt.Errorf("decoding series: %w", err)
	}
	body.Series.Ticker = series
	return body.Series, nil
}

// MarketsPage fetches one page of markets, for callers that need to paginate.
//
// Markets returns the busiest open ones for display; this exists for the
// archive, which wants every settled market rather than a ranked slice.
func (c *Client) MarketsPage(ctx context.Context, series, status, cursor string) ([]Market, string, error) {
	path := "/markets"
	headers, err := c.sign(http.MethodGet, "/trade-api/v2"+path)
	if err != nil {
		return nil, "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, restBase+path, nil)
	if err != nil {
		return nil, "", fmt.Errorf("building markets request: %w", err)
	}
	req.Header = headers

	q := req.URL.Query()
	q.Set("limit", "1000")
	q.Set("status", status)
	q.Set("series_ticker", series)
	if cursor != "" {
		q.Set("cursor", cursor)
	}
	req.URL.RawQuery = q.Encode()

	resp, err := c.http.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("listing %s markets: %w", status, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("listing %s markets: HTTP %d", status, resp.StatusCode)
	}

	var body struct {
		Markets []Market `json:"markets"`
		Cursor  string   `json:"cursor"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, "", fmt.Errorf("decoding markets: %w", err)
	}
	return body.Markets, body.Cursor, nil
}

// Stream holds one WebSocket open and calls emit for every quote and order
// book update. It reconnects with backoff until ctx is cancelled, so it only
// returns on shutdown.
//
// The market set is read through a function rather than passed once, because
// the watchlist changes underneath: daily contracts expire and are replaced,
// and a subscription fixed at startup goes stale within a day. Each reconnect
// picks up whatever the watchlist currently holds.
//
// refresh, if non-nil, cuts the current connection early so a changed
// watchlist takes effect without waiting for the resync timer.
func (c *Client) Stream(ctx context.Context, tickers func() []string, refresh <-chan struct{}, emit func(Event)) error {
	backoff := time.Second

	for ctx.Err() == nil {
		// Cycling the connection periodically is the cheap way to get fresh
		// order book snapshots: books built from deltas drift, and a
		// resubscribe replaces every one of them wholesale.
		streamCtx, cancel := context.WithTimeout(ctx, resyncInterval)

		// A watchlist change closes the socket the same way the timer does, so
		// there is one reconnect path rather than two.
		if refresh != nil {
			go func() {
				select {
				case <-streamCtx.Done():
				case <-refresh:
					cancel()
				}
			}()
		}

		err := c.streamOnce(streamCtx, tickers(), emit)
		cancel()

		if ctx.Err() == nil && streamCtx.Err() != nil {
			c.logger.Info("cycling kalshi stream", "reason", "resync or watchlist change")
			backoff = time.Second
			continue
		}
		if ctx.Err() != nil {
			return nil
		}
		c.logger.Warn("kalshi stream dropped, reconnecting", "error", err, "in", backoff)

		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}

		if backoff *= 2; backoff > 30*time.Second {
			backoff = 30 * time.Second
		}
	}
	return nil
}

func (c *Client) streamOnce(ctx context.Context, tickers []string, emit func(Event)) error {
	headers, err := c.sign(http.MethodGet, wsSignPath)
	if err != nil {
		return err
	}

	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, wsURL, headers)
	if err != nil {
		if resp != nil {
			return fmt.Errorf("dialing kalshi ws: %w (HTTP %d)", err, resp.StatusCode)
		}
		return fmt.Errorf("dialing kalshi ws: %w", err)
	}
	defer conn.Close()

	// Closing the socket is what unblocks ReadJSON below on shutdown; the read
	// deadline is not tied to ctx.
	go func() {
		<-ctx.Done()
		conn.Close()
	}()

	// One subscribe covers all three channels. The order book is far cheaper than it
	// looks -- about 6 messages a second across 60 markets -- because deltas
	// carry a single price level rather than a whole book.
	sub := map[string]any{
		"id":  1,
		"cmd": "subscribe",
		"params": map[string]any{
			"channels":       []string{"ticker", "orderbook_delta", "trade"},
			"market_tickers": tickers,
		},
	}
	if err := conn.WriteJSON(sub); err != nil {
		return fmt.Errorf("subscribing: %w", err)
	}

	c.logger.Info("kalshi stream open", "markets", len(tickers))

	c.connected.Store(true)
	c.subscribed.Store(int64(len(tickers)))
	defer func() {
		c.connected.Store(false)
		c.subscribed.Store(0)
	}()

	for {
		var msg struct {
			Type string          `json:"type"`
			Msg  json.RawMessage `json:"msg"`
		}
		if err := conn.ReadJSON(&msg); err != nil {
			return fmt.Errorf("reading frame: %w", err)
		}

		switch msg.Type {
		case "ticker":
			var t Ticker
			if err := json.Unmarshal(msg.Msg, &t); err != nil {
				c.logger.Warn("decoding ticker", "error", err)
				continue
			}
			emit(t)
		case "trade":
			var t Trade
			if err := json.Unmarshal(msg.Msg, &t); err != nil {
				c.logger.Warn("decoding trade", "error", err)
				continue
			}
			emit(t)
		case "orderbook_snapshot":
			var s BookSnapshot
			if err := json.Unmarshal(msg.Msg, &s); err != nil {
				c.logger.Warn("decoding orderbook snapshot", "error", err)
				continue
			}
			emit(s)
		case "orderbook_delta":
			var d BookDelta
			if err := json.Unmarshal(msg.Msg, &d); err != nil {
				c.logger.Warn("decoding orderbook delta", "error", err)
				continue
			}
			emit(d)
		case "error":
			return fmt.Errorf("kalshi returned an error frame: %s", msg.Msg)
		case "subscribed":
			c.logger.Debug("subscribed", "msg", string(msg.Msg))
		}
	}
}

func parseFloat(s string) float64 {
	f, _ := strconv.ParseFloat(s, 64)
	return f
}
