package zalolib

import (
	"context"
	"errors"
	"strings"
)

// Network is the live chat API. Client implements every method by returning
// ErrProtocolUnavailable or ErrUnsupported after local validation. A future
// transport can implement the same interface once a capture exists.
type Network interface {
	Connect(ctx context.Context) error
	Disconnect(ctx context.Context) error
	Login(ctx context.Context) error
	IsLoggedIn(ctx context.Context) (bool, error)
	Send(ctx context.Context, req SendRequest) (SendResult, error)
	FetchEvents(ctx context.Context) ([]RemoteEvent, error)
	DownloadMedia(ctx context.Context, rawURL string) ([]byte, error)
	PlaceCall(ctx context.Context) error
}

// Client binds one Zalo account to local stores. It does not dial the network.
type Client struct {
	accountID string
	sessions  SessionStore
	cookies   CookieStore
}

// Open checks the account id and the stores. accountID is config.uid.
func Open(accountID string, sessions SessionStore, cookies CookieStore) (*Client, error) {
	if strings.TrimSpace(accountID) == "" || stringsHasNUL(accountID) {
		return nil, invalidf("account id is empty")
	}
	if sessions == nil || cookies == nil {
		return nil, invalidf("session store and cookie store are required")
	}
	return &Client{accountID: accountID, sessions: sessions, cookies: cookies}, nil
}

// AccountID returns the uid this client is bound to.
func (c *Client) AccountID() string { return c.accountID }

// Capabilities returns the protocol boundary.
func (c *Client) Capabilities() []Capability { return Capabilities() }

// SaveLogin validates the record and cookies, refuses a file-store key derived
// from zpw_sek, and writes both stores. The uid must match the client. If the
// cookie write fails, the session write is deleted.
func (c *Client) SaveLogin(ctx context.Context, rec SessionRecord, cookies []Cookie) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	if err := rec.Validate(); err != nil {
		return err
	}
	if !rec.MatchesUser(c.accountID) {
		return invalidf("session uid does not match account")
	}
	if err := ValidateSessionCookies(cookies); err != nil {
		return err
	}
	if err := rejectCookieDerivedKey(c.sessions, cookies); err != nil {
		return err
	}
	if err := rejectCookieDerivedKey(c.cookies, cookies); err != nil {
		return err
	}
	if err := c.sessions.SaveSession(ctx, c.accountID, rec); err != nil {
		return err
	}
	if err := c.cookies.SaveCookies(ctx, c.accountID, cookies); err != nil {
		_ = c.sessions.DeleteSession(ctx, c.accountID)
		return err
	}
	return nil
}

// LoadLogin reads both stores and checks the record still matches this account.
func (c *Client) LoadLogin(ctx context.Context) (SessionRecord, []Cookie, error) {
	if err := ctxErr(ctx); err != nil {
		return SessionRecord{}, nil, err
	}
	rec, err := c.sessions.LoadSession(ctx, c.accountID)
	if err != nil {
		return SessionRecord{}, nil, err
	}
	cookies, err := c.cookies.LoadCookies(ctx, c.accountID)
	if err != nil {
		return SessionRecord{}, nil, err
	}
	if err := rec.Validate(); err != nil {
		return SessionRecord{}, nil, err
	}
	if !rec.MatchesUser(c.accountID) {
		return SessionRecord{}, nil, invalidf("stored session uid does not match account")
	}
	if err := ValidateSessionCookies(cookies); err != nil {
		return SessionRecord{}, nil, err
	}
	return rec, cookies, nil
}

// HasLocalSession reports whether a validated login is stored. It does not
// ask Zalo whether the cookie is still accepted.
func (c *Client) HasLocalSession(ctx context.Context) (bool, error) {
	_, _, err := c.LoadLogin(ctx)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// Logout deletes the local session and cookies. There is no remote logout
// request in the open tree, so a server-side session may remain until it
// expires or the user revokes it.
func (c *Client) Logout(ctx context.Context) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	err1 := c.sessions.DeleteSession(ctx, c.accountID)
	err2 := c.cookies.DeleteCookies(ctx, c.accountID)
	return errors.Join(err1, err2)
}

// Connect returns ErrProtocolUnavailable. The chat socket's address and
// frame format are not in the open tree.
func (c *Client) Connect(ctx context.Context) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	return protocolUnavailable("connect")
}

// Disconnect has no socket to close.
func (c *Client) Disconnect(ctx context.Context) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	return nil
}

// Login returns ErrProtocolUnavailable. The operator must supply an existing
// zpw_sek cookie; this package cannot mint one.
func (c *Client) Login(ctx context.Context) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	return protocolUnavailable("login")
}

// IsLoggedIn cannot be answered without a session-check request.
func (c *Client) IsLoggedIn(ctx context.Context) (bool, error) {
	if err := ctxErr(ctx); err != nil {
		return false, err
	}
	return false, protocolUnavailable("is logged in")
}

// Send validates the request, then returns ErrProtocolUnavailable for text
// and ErrUnsupported for media. It does not invent a remote id.
func (c *Client) Send(ctx context.Context, req SendRequest) (SendResult, error) {
	if err := ctxErr(ctx); err != nil {
		return SendResult{}, err
	}
	if err := req.Validate(); err != nil {
		return SendResult{}, err
	}
	return SendResult{}, protocolUnavailable("send text")
}

// FetchEvents returns ErrProtocolUnavailable. Sync V2 frames are not in the tree.
func (c *Client) FetchEvents(ctx context.Context) ([]RemoteEvent, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	return nil, protocolUnavailable("fetch events")
}

// DownloadMedia accepts only an https URL, then returns ErrProtocolUnavailable.
// The desktop keeps https links and names no download API this package can call.
func (c *Client) DownloadMedia(ctx context.Context, rawURL string) ([]byte, error) {
	if err := ctxErr(ctx); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(rawURL, httpsPrefix) || strings.ContainsAny(rawURL, " \t\r\n") {
		return nil, invalidf("media url must be https")
	}
	return nil, protocolUnavailable("download media")
}

// PlaceCall returns ErrUnsupported. zcall is a separate media plane.
func (c *Client) PlaceCall(ctx context.Context) error {
	if err := ctxErr(ctx); err != nil {
		return err
	}
	return unsupported("call")
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return invalidf("nil context")
	}
	return ctx.Err()
}

func rejectCookieDerivedKey(store any, cookies []Cookie) error {
	fs, ok := store.(*FileStore)
	if !ok || fs == nil {
		return nil
	}
	return fs.EnsureIndependentKey(cookies)
}

var _ Network = (*Client)(nil)
