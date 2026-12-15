package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mdp/qrterminal"

	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/appstate"
	waProto "go.mau.fi/whatsmeow/binary/proto"
	wmstore "go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/sealjay/mcp-whatsapp/internal/ratelimit"
	"github.com/sealjay/mcp-whatsapp/internal/security"
	"github.com/sealjay/mcp-whatsapp/internal/store"
	"github.com/sealjay/mcp-whatsapp/internal/transcribe"
)

// Config configures a new Client.
type Config struct {
	AdoptLegacyStore bool
	StoreDir         string             // directory holding messages.db and whatsapp.db
	Store            *store.Store       // initialized message store
	Logger           waLog.Logger       // optional; defaults to stderr at INFO
	AllowedMediaRoot string             // absolute path; media_path args must live under this
	Redactor         *security.Redactor // optional; defaults to a redacting instance
	LabelsEnabled    bool               // opt in to full app-state events for label sync; default false
	// RateLimiter throttles outbound sends and usync lookups. Optional; New
	// installs one built from ratelimit.DefaultConfig when nil. Pass an
	// explicitly-configured limiter to override the defaults, or leave the
	// field nil on a Client literal (as unit tests do) to disable limiting.
	RateLimiter *ratelimit.Limiter
	// FullHistory asks the phone for a full history sync when this device
	// links (see RequestFullHistory). False keeps whatsmeow's defaults.
	FullHistory bool
	// LinkPreviewsEnabled opts in to link previews for outgoing text (see
	// linkpreview.go): the first http(s) URL is fetched. Default false sends
	// plain text and fetches nothing.
	LinkPreviewsEnabled bool
	// Recovery asks the phone to resend unavailable messages in the listed
	// chats (see recovery.go). Empty = off.
	Recovery RecoveryConfig
}

// Client wraps a whatsmeow.Client together with the message cache and logger.
type Client struct {
	deviceContainer *sqlstore.Container
	pairMu          sync.Mutex
	pairErr         error
	// wa can change at pairing handoff; read it through waClient.
	// waMu guards wa, handlerID and handlerInstalled.
	wa               *whatsmeow.Client
	waMu             sync.RWMutex
	downloadMedia    func(context.Context, whatsmeow.DownloadableMessage) ([]byte, error)
	groupInfo        func(context.Context, types.JID) (*types.GroupInfo, error)
	sendMediaRetry   func(context.Context, *types.MessageInfo, []byte) error
	store            *store.Store
	log              waLog.Logger
	handlerID        uint32
	handlerInstalled bool
	allowedMediaRoot string
	redactor         *security.Redactor
	limiter          *ratelimit.Limiter
	labelsEnabled    bool
	statusMu         sync.RWMutex
	status           ConnectionStatus

	// mediaRetries tracks media retry receipts awaiting the phone's answer
	// (see mediaretry.go); mediaRetryTimeout overrides
	// defaultMediaRetryTimeout when positive.
	mediaRetries      mediaRetryRegistry
	mediaRetryTimeout time.Duration
	// mediaRetryGroupInfo and mediaRetryLIDs replace wa.GetGroupInfo and the
	// device's LID store in tests (see mediaRetrySender).
	mediaRetryGroupInfo func(context.Context, types.JID) (*types.GroupInfo, error)
	mediaRetryLIDs      wmstore.LIDStore
	// Speech-to-text (see transcribe.go). transcribeFn is a test seam.
	transcribeCfg   transcribe.Config
	transcribeFn    func(ctx context.Context, cfg transcribe.Config, path, language string) (transcribe.Result, error)
	transcribeOnce  sync.Once
	transcribeSlots chan struct{}
	mediaOnce       sync.Once
	mediaSlots      chan struct{}
	archive         *mediaArchive
	// isConnected and waSend are wa's IsConnected and SendMessage, used by
	// SendReply, SendReaction, polls and contact cards (waSend through the
	// rate-limited sendMessage); tests replace them.
	isConnected       func() bool
	keyedMarkChatRead func(context.Context, *whatsmeow.Client, string, int) (int, error)
	sendAppState      func(context.Context, appstate.PatchInfo) error
	stickerUpload     func(context.Context, []byte, whatsmeow.MediaType) (whatsmeow.UploadResponse, error)
	waSend            func(context.Context, types.JID, *waProto.Message, ...whatsmeow.SendRequestExtra) (whatsmeow.SendResponse, error)
	fetchAppState     func(context.Context, appstate.WAPatchName, bool, bool) error
	// linkPreview builds link previews for text sends; nil disables them.
	linkPreview *linkPreviewer
	// recovery tracks requests for unavailable messages (see recovery.go);
	// nil when recovery is off. recoveryID replaces wa.GenerateMessageID in
	// tests.
	recovery   *recoveryTracker
	recoveryID func() types.MessageID
}

// newWAClient creates the whatsmeow client for device. whatsmeow logs through
// a redactingLogger, so the JIDs in its own log lines are masked like ours.
func newWAClient(device *wmstore.Device, logger waLog.Logger, redactor *security.Redactor, labelsEnabled bool) *whatsmeow.Client {
	wa := whatsmeow.NewClient(device, redactingLogger{inner: logger, redactor: redactor})
	// whatsmeow reads this during sync; configure it before Connect and never toggle it.
	wa.EmitAppStateEventsOnFullSync = true
	configureMediaDownloads(wa)
	return wa
}

// New constructs a Client. It sets the latest WhatsApp version best-effort,
// opens the whatsmeow sqlstore, and loads the first device. The returned
// Client is NOT connected; call Login or Connect.
func New(ctx context.Context, cfg Config) (*Client, error) {
	if cfg.Store == nil {
		return nil, errors.New("client: Config.Store is required")
	}
	if cfg.StoreDir == "" {
		return nil, errors.New("client: Config.StoreDir is required")
	}

	logger := cfg.Logger
	if logger == nil {
		logger = NewStderrLogger("Client", "INFO", true)
	}

	redactor := cfg.Redactor
	if redactor == nil {
		redactor = &security.Redactor{}
	}

	limiter := cfg.RateLimiter
	if limiter == nil {
		limiter = ratelimit.New(ratelimit.DefaultConfig())
	}

	// Pairing properties are read when the handshake is built, so they
	// must be in place before the first Connect.
	if cfg.FullHistory {
		RequestFullHistory()
	}

	// Best-effort: fetch the latest WhatsApp version so the server doesn't
	// reject us as outdated. Failure here is non-fatal.
	if latest, err := whatsmeow.GetLatestVersion(ctx, nil); err != nil {
		logger.Warnf("Failed to get latest WhatsApp version: %v (using default)", err)
	} else if latest != nil {
		wmstore.SetWAVersion(*latest)
		logger.Infof("Using WhatsApp version: %s", latest.String())
	}

	if err := os.MkdirAll(cfg.StoreDir, 0o700); err != nil {
		return nil, fmt.Errorf("create store dir: %w", err)
	}
	// If the directory already existed (e.g. from a legacy install) tighten
	// it now. Chmod is a no-op when the mode already matches, and best-effort
	// so network/ephemeral mounts (Azure Files SMB, ACA EmptyDir) that reject
	// chmod with EPERM don't abort startup — see store.ChmodBestEffort.
	if err := store.ChmodBestEffort(cfg.StoreDir, 0o700); err != nil {
		return nil, fmt.Errorf("chmod store dir: %w", err)
	}

	dbLog := NewStderrLogger("Database", "INFO", true)
	waPath := filepath.Join(cfg.StoreDir, "whatsapp.db")
	container, err := sqlstore.New(ctx, "sqlite3", "file:"+waPath+"?_foreign_keys=on", redactingLogger{inner: dbLog, redactor: redactor})
	if err != nil {
		return nil, fmt.Errorf("open whatsmeow sqlstore: %w", err)
	}
	keepContainer := false
	defer func() {
		if !keepContainer {
			_ = container.Close()
		}
	}()
	// whatsmeow creates whatsapp.db with the process umask; force 0600
	// (best-effort — see store.ChmodBestEffort for the network-mount rationale).
	if err := store.ChmodBestEffort(waPath, 0o600); err != nil {
		return nil, fmt.Errorf("chmod whatsapp.db: %w", err)
	}

	devices, err := container.GetAllDevices(ctx)
	if err != nil {
		return nil, fmt.Errorf("list saved WhatsApp sessions: %w", err)
	}
	if len(devices) > 1 {
		return nil, errors.New("this store contains multiple WhatsApp sessions; preserve it and use a fresh -store directory")
	}
	if cfg.AdoptLegacyStore && len(devices) != 1 {
		return nil, errors.New("adopting a legacy store requires exactly one saved WhatsApp session")
	}
	var device *wmstore.Device
	if len(devices) == 1 {
		device = devices[0]
	} else {
		device = container.NewDevice()
	}
	account, err := storeAccount(device, len(devices) == 1)
	if err != nil {
		return nil, err
	}
	if err := cfg.Store.CheckAccount(ctx, account, true, cfg.AdoptLegacyStore); err != nil {
		return nil, err
	}
	if account != "" && !cfg.AdoptLegacyStore {
		if err := cfg.Store.RepairOwnNumberChatNames(ctx); err != nil {
			return nil, fmt.Errorf("repair own-number chat names: %w", err)
		}
	}
	if cfg.FullHistory {
		if device.ID != nil {
			logger.Warnf("Full history sync requested, but this device is already linked: it only applies to a new pairing")
		} else {
			logger.Infof("Will ask the phone for a full history sync when pairing")
		}
	}

	wa := newWAClient(device, logger, redactor, cfg.LabelsEnabled)

	// Test seams stay nil so callers use the current session. Pairing can
	// replace wa; individual sends capture the session they use.
	c := &Client{
		wa:               wa,
		deviceContainer:  container,
		store:            cfg.Store,
		log:              logger,
		allowedMediaRoot: cfg.AllowedMediaRoot,
		redactor:         redactor,
		limiter:          limiter,
		labelsEnabled:    cfg.LabelsEnabled,
		status:           ConnectionStatus{State: "disconnected", Since: time.Now().UTC()},
		transcribeCfg:    transcribe.ConfigFromEnv(),
		recovery:         newRecoveryTracker(cfg.Recovery),
	}
	if cfg.LinkPreviewsEnabled {
		c.linkPreview = newLinkPreviewer(security.IsPublicAddr)
	}
	c.configurePairOwner(ctx)
	c.isConnected = func() bool { return c.waClient().IsConnected() }
	c.fetchAppState = func(ctx context.Context, name appstate.WAPatchName, fullSync, onlyIfNotSynced bool) error {
		return c.waClient().FetchAppState(ctx, name, fullSync, onlyIfNotSynced)
	}
	keepContainer = true
	return c, nil
}

// waClient returns the current whatsmeow client. Use it instead of reading
// c.wa, which RebindAfterPairing may replace while other goroutines run.
func (c *Client) waClient() *whatsmeow.Client {
	c.waMu.RLock()
	defer c.waMu.RUnlock()
	return c.wa
}

// ValidateMediaPath is a bound convenience wrapper around
// security.ValidateMediaPath that uses the client's configured allowlist
// root. Callers inside internal/client and internal/mcp should prefer this
// over calling the package-level helper directly.
func (c *Client) ValidateMediaPath(userPath string) (string, error) {
	return security.ValidateMediaPath(userPath, c.allowedMediaRoot)
}

// ValidateOutputPath is the sister wrapper for paths the daemon is about to
// *write* to (e.g. download_media's output_path). Parent dir must exist; the
// final file does not.
func (c *Client) ValidateOutputPath(userPath string) (string, error) {
	return security.ValidateOutputPath(userPath, c.allowedMediaRoot)
}

// IsLoggedIn reports whether the underlying whatsmeow device has a stored
// session. A false return means the next Connect call will emit QR pairing
// events instead of reconnecting.
func (c *Client) IsLoggedIn() bool {
	return c.waClient().Store.ID != nil
}

// QRChannel exposes whatsmeow's pairing QR channel. Must be called before
// Connect when the device is not yet paired. The channel emits QRChannelItem
// events while pairing is in progress and closes on success.
func (c *Client) QRChannel(ctx context.Context) (<-chan whatsmeow.QRChannelItem, error) {
	return c.waClient().GetQRChannel(ctx)
}

// NewPairingSession creates an independent whatsmeow client for one pairing
// attempt while sharing the device store, so its connection teardown cannot
// affect this Client's connection.
func (c *Client) NewPairingSession() *Client {
	device := c.waClient().Store
	if c.deviceContainer != nil {
		device = c.deviceContainer.NewDevice()
	}
	return &Client{
		wa:            newWAClient(device, c.log, c.redactor, c.labelsEnabled),
		store:         c.store,
		log:           c.log,
		redactor:      c.redactor,
		labelsEnabled: c.labelsEnabled,
	}
}

// PreparePairingSession ensures a persisted session is never overwritten by a
// later pairing attempt, including after a failed ownership handoff.
func (c *Client) PreparePairingSession(ctx context.Context) (*Client, error) {
	// A remote logout dispatches its event before deleting the saved device.
	checkCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		devices, err := c.deviceContainer.GetAllDevices(checkCtx)
		if err != nil {
			return nil, err
		}
		if len(devices) == 0 {
			break
		}
		select {
		case <-checkCtx.Done():
			return nil, errors.New("a saved WhatsApp session still exists; restart the daemon before re-pairing")
		case <-tick.C:
		}
	}
	session := c.NewPairingSession()
	session.configurePairOwner(ctx)
	return session, nil
}

func storeAccount(device *wmstore.Device, required bool) (string, error) {
	if !required && device.ID == nil {
		return "", nil
	}
	if device.ID == nil || device.ID.User == "" || device.ID.Server != types.DefaultUserServer {
		return "", errors.New("could not verify the saved WhatsApp account; use a fresh -store directory")
	}
	return device.ID.ToNonAD().String(), nil
}

func (c *Client) configurePairOwner(ctx context.Context) {
	c.waClient().PrePairCallback = func(jid types.JID, _, _ string) bool {
		owner, err := storeAccount(&wmstore.Device{ID: &jid}, true)
		if err == nil {
			err = c.store.CheckAccount(ctx, owner, false, false)
		}
		c.pairMu.Lock()
		c.pairErr = err
		c.pairMu.Unlock()
		return err == nil
	}
}

func (c *Client) PairOwnershipError() error {
	c.pairMu.Lock()
	defer c.pairMu.Unlock()
	return c.pairErr
}

func (c *Client) CommitPairOwner(ctx context.Context) error {
	account, err := storeAccount(c.waClient().Store, true)
	if err != nil {
		return err
	}
	return c.store.CheckAccount(ctx, account, true, false)
}

func (c *Client) AcceptPairing(ctx context.Context, session *Client) error {
	if err := session.CommitPairOwner(ctx); err != nil {
		return err
	}
	// The SDK sets its pairing flag on the original client and uses that
	// same instance for the 515 reconnect and companion bootstrap.
	c.replaceWAClient(session.waClient())
	return nil
}

// RebindAfterPairing replaces the underlying whatsmeow client with a fresh one
// over the same, now paired, device store. whatsmeow records whether a client
// is paired only in NewClient, so a client created before a pairing session
// stored the device ID still treats itself as unpaired. Its next connect logs
// "Received connect success without pairing, ignoring", never completes the
// login, and WhatsApp removes the new companion device a minute or two later
// (issue #127). Call this after a pairing session succeeds and before
// Connect. The old client is disconnected and its event handler removed;
// StartEventHandler installs the handler on the new client.
func (c *Client) RebindAfterPairing() {
	c.rebindDevice(c.waClient().Store)
}

func (c *Client) rebindDevice(device *wmstore.Device) {
	c.replaceWAClient(newWAClient(device, c.log, c.redactor, c.labelsEnabled))
}

func (c *Client) replaceWAClient(next *whatsmeow.Client) {
	c.waMu.Lock()
	old := c.wa
	handlerID, installed := c.handlerID, c.handlerInstalled
	c.wa = next
	c.handlerID = 0
	c.handlerInstalled = false
	c.waMu.Unlock()
	if old != nil && old != next {
		old.Disconnect()
		if installed {
			old.RemoveEventHandler(handlerID)
		}
	}
}

// Logout drops the currently paired device from WhatsApp's server and clears
// the local session. After this call, IsLoggedIn returns false and the next
// Connect will start a fresh pairing flow.
func (c *Client) Logout(ctx context.Context) error {
	if err := c.waClient().Logout(ctx); err != nil {
		return err
	}
	c.trackConnectionEvent(&events.LoggedOut{})
	return nil
}

// ConnectOpts controls the behaviour of Connect.
type ConnectOpts struct {
	// AllowUnpaired skips the "must be paired" guard so that the QR
	// pairing state machine can start. Normal callers leave this false.
	AllowUnpaired bool
}

// errNotPaired is returned when Connect is called without AllowUnpaired on
// a device that has no stored session.
var errNotPaired = errors.New("device not paired; run login first")

// Connect opens the whatsmeow WebSocket. By default it refuses to proceed
// when the device has no stored session; set AllowUnpaired to bypass that
// guard (e.g. during the QR pairing flow).
func (c *Client) Connect(ctx context.Context, opts ConnectOpts) error {
	if !opts.AllowUnpaired && c.waClient().Store.ID == nil {
		return errNotPaired
	}
	return c.waClient().ConnectContext(ctx)
}

// Login runs the QR-code pairing flow. Writes the QR code to qrOut (stdout
// for the `login` subcommand). Blocks until pairing completes or ctx is done.
func (c *Client) Login(ctx context.Context, qrOut io.Writer) error {
	if c.waClient().Store.ID != nil {
		// Already paired; just connect.
		return c.waClient().ConnectContext(ctx)
	}

	qrChan, err := c.waClient().GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("get QR channel: %w", err)
	}
	if err := c.waClient().ConnectContext(ctx); err != nil {
		return fmt.Errorf("connect: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case evt, ok := <-qrChan:
			if !ok {
				if err := c.PairOwnershipError(); err != nil {
					return err
				}
				return errors.New("QR channel closed before pairing completed")
			}
			switch evt.Event {
			case "code":
				fmt.Fprintln(qrOut, "\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, qrOut)
			case "success":
				return c.CommitPairOwner(ctx)
			case "timeout":
				return errors.New("QR code scan timed out")
			default:
				// Other event types ("error", etc.) - surface the code.
				if evt.Event == "" {
					continue
				}
				c.log.Warnf("QR pairing event: %s", evt.Event)
			}
		}
	}
}

// PairPhoneLogin runs the phone-number pairing flow headlessly. Connects,
// requests a pairing code from WhatsApp, writes the formatted code to codeOut,
// and blocks until the phone confirms pairing (or ctx is done).
func (c *Client) PairPhoneLogin(ctx context.Context, phone string, codeOut io.Writer) error {
	if c.waClient().Store.ID != nil {
		// Already paired; just connect.
		return c.waClient().ConnectContext(ctx)
	}

	qrChan, err := c.waClient().GetQRChannel(ctx)
	if err != nil {
		return fmt.Errorf("get QR channel: %w", err)
	}
	if err := c.waClient().ConnectContext(ctx); err != nil {
		return fmt.Errorf("connect: %w", err)
	}

	code, err := c.PairPhone(ctx, phone)
	if err != nil {
		return err
	}
	fmt.Fprintf(codeOut, "\nEnter this code in WhatsApp (Settings → Linked Devices → Link a Device → Link with phone number instead): %s\n", FormatPairingCode(code))

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case evt, ok := <-qrChan:
			if !ok {
				if err := c.PairOwnershipError(); err != nil {
					return err
				}
				return errors.New("QR channel closed before pairing completed")
			}
			switch evt.Event {
			case "success":
				return c.CommitPairOwner(ctx)
			case "timeout":
				return errors.New("pairing code entry timed out")
			case "", "code":
				// "code" is the QR-payload event; irrelevant when pairing
				// by phone number. Skip quietly.
			default:
				c.log.Warnf("pairing event: %s", evt.Event)
			}
		}
	}
}

// Disconnect gracefully disconnects the underlying client.
func (c *Client) Disconnect() {
	if wa := c.waClient(); wa != nil {
		wa.Disconnect()
	}
	c.trackConnectionEvent(&events.Disconnected{})
}

// IsConnected reports whether the underlying whatsmeow client currently
// holds a live WebSocket to WhatsApp. Used by the daemon state machine to
// skip a second Connect call after a pairing-driven connect has already
// established the session.
func (c *Client) IsConnected() bool {
	return c.waClient().IsConnected()
}

// AddLoggedOutHandler registers a callback that fires when whatsmeow emits
// an events.LoggedOut event (i.e. the remote device has revoked this
// session). The callback runs in whatsmeow's event goroutine; keep it
// non-blocking.
func (c *Client) AddLoggedOutHandler(fn func(*events.LoggedOut)) {
	c.waClient().AddEventHandler(func(evt interface{}) {
		if lo, ok := evt.(*events.LoggedOut); ok {
			fn(lo)
		}
	})
}

// WA exposes the underlying whatsmeow client for advanced callers.
func (c *Client) WA() *whatsmeow.Client { return c.waClient() }

// Store returns the message cache.
func (c *Client) Store() *store.Store { return c.store }
