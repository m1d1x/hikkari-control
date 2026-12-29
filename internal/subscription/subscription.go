package subscription

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/m1d1x/hikkari-control/internal/applog"
	"github.com/m1d1x/hikkari-control/internal/capacity"
	"github.com/m1d1x/hikkari-control/internal/config"
	"github.com/m1d1x/hikkari-control/internal/cryptobox"
	"github.com/m1d1x/hikkari-control/internal/db"
	"github.com/m1d1x/hikkari-control/internal/entry"
)

// Batcher is the entry pool as a subscription sees it: an account's batch of
// signed relay records.
type Batcher interface {
	BundleFor(ctx context.Context, account uuid.UUID, meta entry.GrantMeta, haveVersion string) (entry.Bundle, error)
}

// Service issues subscriptions and serves them. A subscription is a random
// token tied to one account of the entry pool; only the token's SHA-256 is
// stored, so the table gives no working link away.
type CapacitySource interface {
	Metrics(context.Context, []string) ([]capacity.Metric, error)
}

type Service struct {
	Capacity CapacitySource
	pool     db.Pool
	batch    Batcher
	keys     []entry.Key
	now      func() time.Time
}

func New(pool db.Pool, batch Batcher, keys []entry.Key) *Service {
	return &Service{pool: pool, batch: batch, keys: keys, now: time.Now}
}

var nameRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// ErrUnknown: no subscription under that token.
var ErrUnknown = errors.New("subscription: unknown token")

// ErrName: an account name that is malformed or already taken.
var ErrName = errors.New("subscription: account name")

// Add creates an account for name and a subscription for it on plan's first
// period, and returns the token — shown once, never stored in the clear.
func (s *Service) Add(ctx context.Context, name, plan string) (string, error) {
	return s.Issue(ctx, Issue{Name: name, Plan: plan})
}

// AddTester is Add for a tester: the account holds every alive relay of the
// fleet, not a batch (hub_accounts.all_relays). Issued by hand only.
func (s *Service) AddTester(ctx context.Context, name, plan string) (string, error) {
	return s.Issue(ctx, Issue{Name: name, Plan: plan, Tester: true})
}

// Issue is a subscription given by hand from the admin console.
type Issue struct {
	Name string
	Plan string
	// Title is what the client shows for the subscription; "" for «hikkari».
	Title string
	// Tester: the account holds the whole fleet and the client that imports
	// the link turns tester mode on (hub_accounts.all_relays).
	Tester bool
	// Nodes is the fleet picked by hand (entry.SetAccountNodes); none for
	// the pool's batch.
	Nodes []string
}

// ErrTitle: a title that is too long or holds control characters.
var ErrTitle = errors.New("subscription: title")

// MaxTitle is the longest title, in characters.
const MaxTitle = 64

// cleanTitle trims a title; "" stays "" (no title).
func cleanTitle(t string) (string, error) {
	t = strings.TrimSpace(t)
	if !utf8.ValidString(t) || utf8.RuneCountInString(t) > MaxTitle || strings.ContainsFunc(t, unicode.IsControl) {
		return "", fmt.Errorf("%w: up to %d characters, no control characters", ErrTitle, MaxTitle)
	}
	return t, nil
}

// Issue creates the account and subscription in one transaction and returns
// the token — shown once, never stored in the clear.
func (s *Service) Issue(ctx context.Context, in Issue) (string, error) {
	title, err := cleanTitle(in.Title)
	if err != nil {
		return "", err
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after Commit
	if _, err := s.plan(ctx, tx, in.Plan, true); err != nil {
		return "", err
	}
	token, account, err := s.AddIn(ctx, tx, in.Name, in.Plan, "")
	if err != nil {
		return "", err
	}
	if _, err := tx.Exec(ctx, `UPDATE hub_accounts SET all_relays = $2, title = nullif($3, '') WHERE id = $1`,
		account, in.Tester, title); err != nil {
		return "", err
	}
	if len(in.Nodes) > 0 {
		if err := entry.SetAccountNodes(ctx, tx, account, in.Nodes); err != nil {
			return "", err
		}
	}
	return token, tx.Commit(ctx)
}

// SetTitle changes what the client shows for name's subscription; "" for
// «hikkari». The client reads it on its next fetch.
func (s *Service) SetTitle(ctx context.Context, name, title string) error {
	title, err := cleanTitle(title)
	if err != nil {
		return err
	}
	tag, err := s.pool.Exec(ctx, `UPDATE hub_accounts SET title = nullif($2, '') WHERE name = $1`, name, title)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrUnknown
	}
	return nil
}

// SetFleet makes slugs the fleet of name's subscription, already handed out
// or not; none returns it to the pool's batch. The relays off the fleet stop
// taking its key at their next pulse; the client gets the new links on its
// next fetch.
func (s *Service) SetFleet(ctx context.Context, name string, slugs []string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // no-op after Commit
	var account uuid.UUID
	err = tx.QueryRow(ctx, `SELECT id FROM hub_accounts WHERE name = $1`, name).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrUnknown
	}
	if err != nil {
		return err
	}
	if err := entry.SetAccountNodes(ctx, tx, account, slugs); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// AddIn is Add inside the caller's transaction, so a payment and the
// subscription it buys commit together (internal/billing): plan may have been
// retired since it was bought. email is the buyer's, "" for none.
func (s *Service) AddIn(ctx context.Context, tx pgx.Tx, name, plan, email string) (string, uuid.UUID, error) {
	if !nameRe.MatchString(name) {
		return "", uuid.Nil, fmt.Errorf("%w %q: want [a-z0-9_-], 1..32", ErrName, name)
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", uuid.Nil, err
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sealed, err := cryptobox.EncryptString(token)
	if err != nil {
		return "", uuid.Nil, fmt.Errorf("subscription: seal token: %w", err)
	}
	p, err := s.plan(ctx, tx, plan, false)
	if err != nil {
		return "", uuid.Nil, err
	}
	// The entry pool grants relays to accounts (entry_grants.account_id →
	// hub_accounts.id), independent of administrator credentials.
	var account uuid.UUID
	if err := tx.QueryRow(ctx,
		`INSERT INTO hub_accounts (name, email) VALUES ($1, nullif($2, '')) RETURNING id`, name, email).Scan(&account); err != nil {
		if pg := (*pgconn.PgError)(nil); errors.As(err, &pg) && pg.Code == "23505" {
			return "", uuid.Nil, fmt.Errorf("%w %q: taken", ErrName, name)
		}
		return "", uuid.Nil, fmt.Errorf("subscription: account %q: %w", name, err)
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO hub_subscriptions (token_hash, token_sealed, account_id) VALUES ($1, $2, $3)`,
		tokenHash(token), sealed, account); err != nil {
		return "", uuid.Nil, err
	}
	if err := insertAccessKey(ctx, tx, account); err != nil {
		return "", uuid.Nil, err
	}
	if err := s.startPeriod(ctx, tx, account, p); err != nil {
		return "", uuid.Nil, err
	}
	return token, account, nil
}

// Revoke ends name's subscription. The account and its grants stay, so the
// pool's bookkeeping is untouched; the link stops working at once.
func (s *Service) Revoke(ctx context.Context, name string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE hub_subscriptions SET revoked_at = now()
		WHERE revoked_at IS NULL AND account_id = (SELECT id FROM hub_accounts WHERE name = $1)`, name)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrUnknown
	}
	return nil
}

func tokenHash(token string) []byte {
	h := sha256.Sum256([]byte(token))
	return h[:]
}

// Account is the account a live-or-ended, unrevoked subscription token
// belongs to.
func (s *Service) Account(ctx context.Context, token string) (uuid.UUID, error) {
	return s.account(ctx, token)
}

// URL is the account's subscription link, read back from the sealed token.
// ErrUnknown for a revoked subscription or one issued before tokens were
// sealed: its link exists only where it was handed out.
func (s *Service) URL(ctx context.Context, account uuid.UUID) (string, error) {
	var sealed []byte
	err := s.pool.QueryRow(ctx, `
		SELECT token_sealed FROM hub_subscriptions
		WHERE account_id = $1 AND revoked_at IS NULL AND token_sealed IS NOT NULL`, account).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnknown
	}
	if err != nil {
		return "", err
	}
	token, err := cryptobox.DecryptString(sealed)
	if err != nil {
		return "", fmt.Errorf("subscription: open token: %w", err)
	}
	return LinkURL(token), nil
}

// URLOf is URL for the account named name.
func (s *Service) URLOf(ctx context.Context, name string) (string, error) {
	var account uuid.UUID
	err := s.pool.QueryRow(ctx, `SELECT id FROM hub_accounts WHERE name = $1`, name).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrUnknown
	}
	if err != nil {
		return "", err
	}
	return s.URL(ctx, account)
}

// RenewURL is the page that sells token's subscription its next period.
func RenewURL(token string) string {
	return config.Default().BaseURL() + "/pay#renew=" + token
}

// LinkURL is the subscription link of token.
func LinkURL(token string) string {
	return config.Default().SubURL() + "/sub/" + token
}

func (s *Service) account(ctx context.Context, token string) (uuid.UUID, error) {
	var account uuid.UUID
	err := s.pool.QueryRow(ctx,
		`SELECT account_id FROM hub_subscriptions WHERE token_hash = $1 AND revoked_at IS NULL`, tokenHash(token)).Scan(&account)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, ErrUnknown
	}
	return account, err
}

// Links is the subscriber's batch as client links, in the batch's order.
// The default format stays compatible with ordinary VPN clients.
func (s *Service) Links(ctx context.Context, token string) ([]string, error) {
	return s.LinksFor(ctx, token, "")
}

// LinksFor opts into the full Hysteria2 contract (finalmask, certificate pin)
// only for an explicit Xray subscription; every other client gets the
// salamander link pinned by public key (SingBoxHysteriaLink), never one with
// its pin dropped.
func (s *Service) LinksFor(ctx context.Context, token, engine string) ([]string, error) {
	account, err := s.account(ctx, token)
	if err != nil {
		return nil, err
	}
	return s.links(ctx, account, engine, awgCaps{}, 0, false, false, false, false, false, false)
}

// featuresHeader is how a client says what it can dial beyond what every client
// can. AmneziaWG needs it: the clients released before it write a config their
// sing-box refuses as a whole, so one such link would take every other server
// down with it. A client that does not say gets the rest.
const featuresHeader = "Hikkari-Features"

const featureAmneziaWG = "amneziawg"

// featureAmneziaWG31 is a client that carries AmneziaWG 3.1's parameters. One
// that only says featureAmneziaWG refuses a 3.1 config (hikkari-client 1.0.52)
// or, older, drops the parameters and gets no answer; it gets the 2.0 relays.
const featureAmneziaWG31 = "amneziawg-3.1"

// awgCaps is which AmneziaWG relays a client can dial.
type awgCaps struct{ v20, v31 bool }

// dials reports whether a client with these caps can dial rec.
func (c awgCaps) dials(rec entry.RelayRecord) bool {
	if rec.AwgParams != nil && rec.AwgParams.AwgV3.IsSet() {
		return c.v31
	}
	return c.v20
}

// wantsAwg reads featuresHeader, a comma-separated list. 3.1 is said on top of
// AmneziaWG, never instead of it.
func wantsAwg(h http.Header) awgCaps {
	var c awgCaps
	for _, f := range strings.Split(h.Get(featuresHeader), ",") {
		switch strings.TrimSpace(f) {
		case featureAmneziaWG:
			c.v20 = true
		case featureAmneziaWG31:
			c.v31 = true
		}
	}
	c.v31 = c.v31 && c.v20
	return c
}

// networkHeader is the subscriber's network as the client resolves it from
// the database embedded in it (hikkari-client engine/core/netinfo): «AS12389».
// The hub never sees the subscriber's address, so this is the only way it
// learns the network; a node's knobs for that network then stand in for its
// own (entry_node_network_knobs). Absent or malformed is no known network.
const networkHeader = "Hikkari-Network"

// networkOf reads networkHeader; 0 is no known network.
func networkOf(h http.Header) uint32 {
	v, ok := strings.CutPrefix(strings.TrimSpace(h.Get(networkHeader)), "AS")
	if !ok || v == "" || v[0] == '0' {
		return 0
	}
	n, err := strconv.ParseUint(v, 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

// hikkari: the client's core speaks Hikkari v1 (feature "hikkari"); only such a
// client is given hikkari+v1:// links. hikkariDup: it speaks v1.02 too (feature
// "hikkari-dup") and its links say dup=1. hikkariEntries: it dials several
// entries of a cascade (feature "hikkari-entries", protocol v1.07) and a
// cascade link names its further entries. entriesApart: it keeps a call on one
// of them (feature "hikkari-entries-apart", v1.09); a client that does not
// would send a call to two relays at once when the entries stand apart, so it
// is given entry 0 alone.
func (s *Service) links(ctx context.Context, account uuid.UUID, engine string, awg awgCaps, asn uint32, naive, hikkari, hikkariDup, countryEgress, hikkariEntries, entriesApart bool) ([]string, error) {
	key, err := s.accessKey(ctx, account)
	if err != nil {
		return nil, err
	}
	b, err := s.batch.BundleFor(ctx, account, entry.GrantMeta{}, "")
	if err != nil {
		return nil, err
	}
	nodes := map[string]entry.NodeName{}
	if registry, ok := s.batch.(interface {
		NodeNamesFor(context.Context, uint32) (map[string]entry.NodeName, error)
	}); ok {
		nodes, err = registry.NodeNamesFor(ctx, asn)
		if err != nil {
			return nil, err
		}
	}
	via, err := s.cascadeOf(ctx, account)
	if err != nil {
		return nil, err
	}
	if via != nil && via.apart && !entriesApart {
		hikkariEntries = false
	}
	var countries countryPorts
	if via != nil && countryEgress && hikkari && engine != "xray" {
		countries, err = s.countryPortsOf(ctx, account)
		if err != nil {
			return nil, err
		}
	}
	// A fleet picked by hand: only its nodes are served. A tester's account
	// holds grants on the whole fleet and is cut here; anyone else's grants
	// already are the pick (entry.SetAccountNodes).
	pinned, err := entry.AccountNodes(ctx, s.pool, account)
	if err != nil {
		return nil, err
	}
	now := s.now()
	links := make([]string, 0, len(b.Relays))
	for _, raw := range b.Relays {
		rec, err := entry.OpenRecord(raw, s.keys, now)
		if err != nil {
			// A record the hub cannot open is the hub's own fault, not the
			// subscriber's: logged, and the rest of the batch still served.
			applog.Error(ctx, "subscription", "relay record not opened", applog.F("err", err.Error()))
			continue
		}
		if len(pinned) > 0 && !slices.Contains(pinned, nodes[rec.Name].Slug) {
			continue
		}
		if via != nil {
			// A cascade account is served only its links through the entry
			// (cascade.go).
			if !hikkari || engine == "xray" {
				continue
			}
			if countries.relay != "" && countries.relay != rec.Name {
				continue
			}
			if link, ok := via.link(withKey(rec, key), nodes[rec.Name].Label, hikkariDup, hikkariEntries); ok {
				de := ""
				if hikkariEntries {
					de = via.entries(rec.Name, true)
				}
				links = append(links, countries.links(link, de)...)
			}
			continue
		}
		if rec.Proto == entry.ProtoNaive && (!naive || engine == "xray") {
			continue
		}
		if rec.Proto == entry.ProtoHikkari && (!hikkari || engine == "xray") {
			continue
		}
		render := Link
		if rec.Proto == entry.ProtoHikkari {
			render = func(r entry.RelayRecord) (string, error) { return HikkariLink(r, hikkariDup) }
		}
		if rec.Proto == entry.ProtoHysteria2 && engine != "xray" {
			render = SingBoxHysteriaLink
		}
		if rec.Proto == entry.ProtoAmneziaWG {
			if !awg.dials(rec) {
				continue
			}
			if err := s.ensureAwgKey(ctx, account, &key); err != nil {
				return nil, err
			}
			// Named like every other link: the node's name as its title, its
			// slug on the link for the downdetector and the capacity metrics.
			render = awgLinkFor(nodes[rec.Name])
		}
		link, err := render(withKey(rec, key))
		if err == nil {
			link = namedLink(link, nodes[rec.Name], coversOf(rec))
		}
		if err != nil {
			continue
		}
		links = append(links, link)
	}
	return links, nil
}

// coversOf is the Reality covers a relay serves; none for other protocols.
func coversOf(rec entry.RelayRecord) []string {
	if rec.Proto == entry.ProtoVlessRealityVision && rec.RealityParams != nil {
		return rec.RealityParams.Covers
	}
	return nil
}

// namedLink puts a relay's logical node on its link: the name a subscriber
// reads, the id the downdetector keys on and the node's knobs (fingerprint,
// SNI, ALPN), all surviving the relay's replacement. A relay with no node yet
// keeps the link it was rendered with. covers are the relay's Reality covers:
// the node's SNI is taken only when the relay serves it, since a name the
// relay does not accept would make the link dead rather than different.
func namedLink(link string, node entry.NodeName, covers []string) string {
	u, err := url.Parse(link)
	if err != nil || node.Slug == "" {
		return link
	}
	q := u.Query()
	q.Set("hikkari-node", "n:"+node.Slug)
	// Only a link that names a fingerprint takes the node's own: one without
	// (Hysteria2) has no TLS fingerprint to choose.
	if node.Fingerprint != "" && q.Get("fp") != "" {
		q.Set("fp", node.Fingerprint)
	}
	if node.SNI != "" && q.Get("security") == "reality" && slices.Contains(covers, node.SNI) {
		q.Set("sni", node.SNI)
	}
	// ALPN is the client's offer in its ClientHello; only TLS links have one.
	if node.ALPN != "" && u.Scheme == "vless" && (q.Get("security") == "reality" || q.Get("security") == "tls") {
		q.Set("alpn", node.ALPN)
	}
	u.RawQuery = q.Encode()
	if node.Label != "" {
		u.Fragment = node.Label
	}
	return u.String()
}

// Handler serves GET /sub/{token}: base64 of the links, one per line — the
// common subscription format. The token is the only credential; an unknown
// one gets the same 404 as a wrong path.
func (s *Service) Handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Add("Vary", "Accept, Hikkari-Features")
		token := r.PathValue("token")
		if len(token) < 16 || len(token) > 64 {
			http.NotFound(w, r)
			return
		}
		engine := r.URL.Query().Get("engine")
		if engine != "" && engine != "xray" {
			http.Error(w, "unsupported subscription engine", http.StatusBadRequest)
			return
		}
		account, err := s.account(r.Context(), token)
		if errors.Is(err, ErrUnknown) {
			if s.revoked(r.Context(), token) {
				// Revoked for good: our client deletes the subscription and
				// its profiles (hikkari-client engine/core/api). A token
				// never issued stays a plain 404, like a wrong path.
				w.Header().Set(revokedHeader, "revoked")
				http.Error(w, "subscription revoked", http.StatusGone)
				return
			}
			http.NotFound(w, r)
			return
		}
		if err == nil && r.Method == http.MethodHead && r.URL.Query().Get("country-status") == "1" {
			s.serveCountryStatus(w, r, account)
			return
		}
		var links []string
		var terms Terms
		if err == nil {
			terms, err = s.terms(r.Context(), account)
		}
		var look look
		if err == nil {
			look, err = s.lookOf(r.Context(), account)
		}
		if err == nil && wantsSubscriptionPage(r) {
			s.servePage(w, r, token)
			return
		}
		if err == nil {
			links, err = s.links(r.Context(), account, engine, wantsAwg(r.Header), networkOf(r.Header), hasNaiveFeature(r.Header), hasFeature(r.Header, "hikkari"), hasFeature(r.Header, "hikkari-dup"), hasFeature(r.Header, "hikkari-country-egress"), hasFeature(r.Header, "hikkari-entries"), hasFeature(r.Header, "hikkari-entries-apart"))
		}
		if err != nil {
			applog.Error(r.Context(), "subscription", "batch failed", applog.F("err", err.Error()))
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		var relayMetrics []capacity.Metric
		if s.Capacity != nil {
			keys := make([]string, 0, len(links))
			// The client matches numbers on its link's Key; they are measured
			// under its MeasuredKey (no dup on a Hikkari link).
			served := map[string][]string{}
			for _, link := range links {
				key, measured := capacity.Key(link), capacity.MeasuredKey(link)
				if key == "" || measured == "" {
					continue
				}
				if served[measured] == nil {
					keys = append(keys, measured)
				}
				if !slices.Contains(served[measured], key) {
					served[measured] = append(served[measured], key)
				}
			}
			metricContext, cancelMetrics := context.WithTimeout(r.Context(), 250*time.Millisecond)
			metrics, capacityErr := s.Capacity.Metrics(metricContext, keys)
			cancelMetrics()
			if capacityErr == nil {
				relayMetrics = make([]capacity.Metric, 0, len(metrics))
				for _, m := range metrics {
					for _, key := range served[m.Key] {
						m.Key = key
						relayMetrics = append(relayMetrics, m)
					}
				}
				metrics = relayMetrics
				w.Header().Set(capacity.Header, capacity.Encode(metrics))
			} else {
				applog.Error(r.Context(), "capacity", "subscription summary unavailable")
			}
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Profile-Title", "base64:"+base64.StdEncoding.EncodeToString([]byte(look.title)))
		w.Header().Set("Profile-Update-Interval", "1")
		// The links stay served after the period ends or the traffic runs
		// out: the relays no longer let the key through (keys.go), and the
		// client reads why from here.
		w.Header().Set("Subscription-Userinfo", terms.userinfo())
		// Where the subscriber renews: the landing's checkout, told which
		// subscription to extend in the fragment, which reaches no server.
		w.Header().Set("Profile-Web-Page-Url", RenewURL(token))
		if slices.Contains(strings.FieldsFunc(r.Header.Get("Hikkari-Features"), func(r rune) bool { return r == ',' || r == ' ' }), "relay-metrics-v2") {
			// tester rides inside the sealed body: only the token's holder
			// reads it and nobody on the way can set it.
			body, err := json.Marshal(struct {
				Version int               `json:"version"`
				Links   []string          `json:"links"`
				Metrics []capacity.Metric `json:"metrics"`
				Tester  bool              `json:"tester,omitempty"`
			}{2, links, relayMetrics, look.tester})
			if err == nil {
				body, err = sealSubscription(token, body)
			}
			if err != nil {
				http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
				return
			}
			// No plaintext measurement header on the sealed response.
			w.Header().Del(capacity.Header)
			w.Header().Set("Content-Type", metricsContentType)
			_, _ = w.Write(body)
			return
		}
		_, _ = w.Write([]byte(base64.StdEncoding.EncodeToString([]byte(strings.Join(links, "\n")))))
	}
}

func hasNaiveFeature(h http.Header) bool { return hasFeature(h, "naive") }

func hasFeature(h http.Header, want string) bool {
	for _, feature := range strings.Split(h.Get(featuresHeader), ",") {
		if strings.TrimSpace(feature) == want {
			return true
		}
	}
	return false
}

// revokedHeader marks a 410 as the subscription's end, not a front's refusal.
const revokedHeader = "Hikkari-Subscription"

// revoked: token is a subscription that was revoked. A failed read answers
// false, a plain 404: the client then keeps what it has.
func (s *Service) revoked(ctx context.Context, token string) bool {
	var gone bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM hub_subscriptions WHERE token_hash = $1 AND revoked_at IS NOT NULL)`,
		tokenHash(token)).Scan(&gone)
	return err == nil && gone
}

// look is how the client shows a subscription: its title and whether the
// install that imports it is a tester's.
type look struct {
	title  string
	tester bool
}

func (s *Service) lookOf(ctx context.Context, account uuid.UUID) (look, error) {
	var l look
	err := s.pool.QueryRow(ctx, `SELECT coalesce(title, 'hikkari'), all_relays FROM hub_accounts WHERE id = $1`, account).
		Scan(&l.title, &l.tester)
	return l, err
}
