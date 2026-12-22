// Package wa runs one whatsmeow client per WhatsApp number and turns WhatsApp activity into events.
package wa

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"
	"golang.org/x/time/rate"
	"google.golang.org/protobuf/proto"

	"wa-interface/internal/db"
	"wa-interface/internal/events"
)

var (
	ErrNotConnected     = errors.New("number is not connected to WhatsApp")
	ErrAlreadyConnected = errors.New("number is already connected; log it out first to pair again")
	ErrNotPairing       = errors.New("number is not waiting for pairing; start pairing first")
)

// Number statuses.
const (
	StatusPending      = "pending"      // created, never paired
	StatusPairing      = "pairing"      // waiting for QR scan / pair code
	StatusConnected    = "connected"    // online
	StatusDisconnected = "disconnected" // temporarily offline, reconnecting
	StatusLoggedOut    = "logged_out"   // unlinked from the phone, needs pairing again
	StatusBanned       = "banned"       // temporarily banned by WhatsApp
	StatusError        = "error"
)

type Manager struct {
	db         *db.DB
	bus        *events.Bus
	container  *sqlstore.Container
	log        *slog.Logger
	waLog      waLog.Logger
	http       *http.Client
	publicURL  string
	maxMedia   int64
	recipients sync.Map // numberID|digits -> cachedRecipient

	// Intercept, when set before Start, sees every incoming direct text message first.
	// Returning true consumes it: it is neither stored nor published. It must not block.
	Intercept func(ctx context.Context, in Incoming) bool

	mu       sync.RWMutex
	sessions map[string]*Session
}

// Incoming is a direct (non-group) text message received by a number.
type Incoming struct {
	NumberID string
	Phone    string // sender's phone number, digits only
	Name     string
	Text     string
}

type Session struct {
	m         *Manager
	NumberID  string
	AccountID string
	Client    *whatsmeow.Client
	limiter   *rate.Limiter

	mu       sync.Mutex
	pairing  bool
	qr       string
	qrAt     time.Time
	stopPair context.CancelFunc
}

type Options struct {
	DB            *db.DB
	Bus           *events.Bus
	Container     *sqlstore.Container
	Log           *slog.Logger
	WALog         waLog.Logger
	DeviceName    string
	HTTP          *http.Client // used to fetch media by URL (SSRF-safe client)
	PublicURL     string
	MaxMediaBytes int64
}

func NewManager(o Options) *Manager {
	store.DeviceProps.Os = proto.String(o.DeviceName)
	return &Manager{db: o.DB, bus: o.Bus, container: o.Container, log: o.Log, waLog: o.WALog, http: o.HTTP,
		publicURL: o.PublicURL, maxMedia: o.MaxMediaBytes, sessions: map[string]*Session{}}
}

// Start reconnects every number that has a paired device.
func (m *Manager) Start(ctx context.Context) error {
	numbers, err := m.db.ListPairedNumbers(ctx)
	if err != nil {
		return err
	}
	for i, n := range numbers {
		n := n
		go func(delay time.Duration) {
			time.Sleep(delay)
			if err := m.connectExisting(ctx, n); err != nil {
				m.log.Error("reconnect number", "number", n.ID, "err", err)
			}
		}(time.Duration(i) * 300 * time.Millisecond)
	}
	m.log.Info("whatsapp sessions starting", "count", len(numbers))
	return nil
}

func (m *Manager) Shutdown() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range m.sessions {
		s.Client.Disconnect()
	}
}

func (m *Manager) newSession(n *db.Number, device *store.Device) *Session {
	cli := whatsmeow.NewClient(device, m.waLog.Sub(n.ID))
	cli.EnableAutoReconnect = true
	rpm := n.RatePerMinute
	if rpm <= 0 {
		rpm = 20
	}
	s := &Session{m: m, NumberID: n.ID, AccountID: n.AccountID, Client: cli,
		limiter: rate.NewLimiter(rate.Every(time.Minute/time.Duration(rpm)), min(rpm, 5))}
	cli.AddEventHandler(s.handle)
	return s
}

func (m *Manager) put(s *Session) {
	m.mu.Lock()
	old, ok := m.sessions[s.NumberID]
	m.sessions[s.NumberID] = s
	m.mu.Unlock()
	if ok && old != s {
		old.close()
	}
}

func (m *Manager) get(numberID string) *Session {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[numberID]
}

func (m *Manager) drop(numberID string) {
	m.mu.Lock()
	s, ok := m.sessions[numberID]
	if ok {
		delete(m.sessions, numberID)
	}
	m.mu.Unlock()
	if ok {
		s.close()
	}
}

// dropIf removes the session only if it is still the current one for its number.
func (m *Manager) dropIf(s *Session) bool {
	m.mu.Lock()
	cur, ok := m.sessions[s.NumberID]
	if ok && cur == s {
		delete(m.sessions, s.NumberID)
	}
	m.mu.Unlock()
	s.close()
	return ok && cur == s
}

func (m *Manager) isCurrent(s *Session) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sessions[s.NumberID] == s
}

func (s *Session) close() {
	s.mu.Lock()
	if s.stopPair != nil {
		s.stopPair()
		s.stopPair = nil
	}
	s.mu.Unlock()
	s.Client.Disconnect()
}

func (m *Manager) connectExisting(ctx context.Context, n *db.Number) error {
	jid, err := types.ParseJID(*n.DeviceJID)
	if err != nil {
		return err
	}
	device, err := m.container.GetDevice(ctx, jid)
	if err != nil {
		return err
	}
	if device == nil {
		_ = m.db.ClearNumberDevice(ctx, n.ID)
		m.setStatus(ctx, n.ID, n.AccountID, StatusLoggedOut, "session not found in store, pair again", "number.logged_out")
		return nil
	}
	s := m.newSession(n, device)
	m.put(s)
	return s.Client.Connect()
}

// Session returns a connected, logged-in session.
func (m *Manager) Session(numberID string) (*Session, error) {
	s := m.get(numberID)
	if s == nil || !s.Client.IsLoggedIn() || !s.Client.IsConnected() {
		return nil, ErrNotConnected
	}
	return s, nil
}

// IsOnline reports live connection state (used to enrich API responses).
func (m *Manager) IsOnline(numberID string) bool {
	s := m.get(numberID)
	return s != nil && s.Client.IsLoggedIn() && s.Client.IsConnected()
}

// StartPairing creates a fresh device and starts emitting QR codes for it.
func (m *Manager) StartPairing(ctx context.Context, n *db.Number) error {
	if s := m.get(n.ID); s != nil && s.Client.IsLoggedIn() {
		return ErrAlreadyConnected
	}
	m.drop(n.ID)
	if n.DeviceJID != nil {
		// Stale device from an earlier pairing: delete it so we start clean.
		if jid, err := types.ParseJID(*n.DeviceJID); err == nil {
			if dev, err := m.container.GetDevice(ctx, jid); err == nil && dev != nil {
				_ = dev.Delete(ctx)
			}
		}
		_ = m.db.ClearNumberDevice(ctx, n.ID)
	}
	s := m.newSession(n, m.container.NewDevice())
	pairCtx, cancel := context.WithCancel(context.Background())
	qrChan, err := s.Client.GetQRChannel(pairCtx)
	if err != nil {
		cancel()
		return err
	}
	s.mu.Lock()
	s.pairing, s.stopPair = true, cancel
	s.mu.Unlock()
	m.put(s)
	if err := s.Client.Connect(); err != nil {
		cancel()
		m.drop(n.ID)
		return fmt.Errorf("connect to WhatsApp: %w", err)
	}
	m.setStatus(ctx, n.ID, n.AccountID, StatusPairing, "", "")
	go s.watchQR(qrChan)
	return nil
}

func (s *Session) watchQR(ch <-chan whatsmeow.QRChannelItem) {
	ctx := context.Background()
	for item := range ch {
		if !s.m.isCurrent(s) {
			return
		}
		switch item.Event {
		case whatsmeow.QRChannelEventCode:
			s.mu.Lock()
			s.qr, s.qrAt = item.Code, time.Now()
			s.mu.Unlock()
		case "success":
			s.mu.Lock()
			s.pairing, s.qr = false, ""
			s.mu.Unlock()
			return
		case "timeout":
			s.endPairing()
			if s.m.dropIf(s) {
				s.m.setStatus(ctx, s.NumberID, s.AccountID, StatusPending, "pairing timed out, start pairing again", "number.pairing_expired")
			}
			return
		case whatsmeow.QRChannelEventError:
			s.endPairing()
			detail := "pairing failed"
			if item.Error != nil {
				detail = item.Error.Error()
			}
			if s.m.dropIf(s) {
				s.m.setStatus(ctx, s.NumberID, s.AccountID, StatusError, detail, "number.pairing_failed")
			}
			return
		default:
			s.m.log.Warn("pairing event", "number", s.NumberID, "event", item.Event)
		}
	}
}

func (s *Session) endPairing() {
	s.mu.Lock()
	s.pairing, s.qr = false, ""
	s.mu.Unlock()
}

// PairingState returns the current QR code and whether the session is waiting for pairing.
func (m *Manager) PairingState(numberID string) (qr string, pairing bool) {
	s := m.get(numberID)
	if s == nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.qr, s.pairing
}

// PairCode asks WhatsApp for an 8-character code to type on the phone instead of scanning the QR.
func (m *Manager) PairCode(ctx context.Context, numberID, phone string) (string, error) {
	s := m.get(numberID)
	if s == nil {
		return "", ErrNotPairing
	}
	s.mu.Lock()
	pairing := s.pairing
	s.mu.Unlock()
	if !pairing {
		return "", ErrNotPairing
	}
	// The QR channel must have produced its first code before a phone code can be requested.
	deadline := time.Now().Add(15 * time.Second)
	for {
		if qr, _ := m.PairingState(numberID); qr != "" || time.Now().After(deadline) {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	return s.Client.PairPhone(ctx, phone, true, whatsmeow.PairClientChrome, "Chrome (Linux)")
}

// Logout unlinks the device from the phone.
func (m *Manager) Logout(ctx context.Context, numberID string) error {
	s := m.get(numberID)
	if s != nil && s.Client.IsLoggedIn() {
		if err := s.Client.Logout(ctx); err != nil {
			m.log.Warn("logout", "number", numberID, "err", err)
		}
	}
	m.drop(numberID)
	return nil
}

// Reconnect forces a new connection for a paired number.
func (m *Manager) Reconnect(ctx context.Context, n *db.Number) error {
	if n.DeviceJID == nil {
		return ErrNotConnected
	}
	m.drop(n.ID)
	return m.connectExisting(ctx, n)
}

// SetRate updates the send rate limit of a live session.
func (m *Manager) SetRate(numberID string, perMinute int) {
	if s := m.get(numberID); s != nil && perMinute > 0 {
		s.limiter.SetLimit(rate.Every(time.Minute / time.Duration(perMinute)))
		s.limiter.SetBurst(min(perMinute, 5))
	}
}

func (m *Manager) numberRef(ctx context.Context, numberID string) *events.NumberRef {
	n, err := m.db.GetNumber(ctx, numberID)
	if err != nil {
		return &events.NumberRef{ID: numberID}
	}
	return &events.NumberRef{ID: n.ID, Label: n.Label, Phone: n.Phone}
}

// setStatus stores a status change and, if it changed and eventType is set, publishes an event.
func (m *Manager) setStatus(ctx context.Context, numberID, accountID, status, detail, eventType string) {
	var d *string
	if detail != "" {
		d = &detail
	}
	changed, err := m.db.SetNumberStatus(ctx, numberID, status, d)
	if err != nil {
		m.log.Error("set number status", "number", numberID, "err", err)
		return
	}
	if changed && eventType != "" {
		data := map[string]any{"status": status}
		if detail != "" {
			data["detail"] = detail
		}
		_, _ = m.bus.Publish(ctx, accountID, m.numberRef(ctx, numberID), eventType, data)
	}
}
