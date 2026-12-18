// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"go.mau.fi/util/l10n"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/bridgev2"
	"maunium.net/go/mautrix/bridgev2/database"
	"maunium.net/go/mautrix/id"
)

const (
	LoginFlowIDCookies = "cookies"

	LoginStepIDCookies  = "fi.mau.zalo.cookies"
	LoginStepIDComplete = "fi.mau.zalo.complete"

	// SessionCookieName is the HttpOnly cookie the official web app sets after login.
	// The live opener exchanges it for the authenticated API session metadata.
	SessionCookieName = "zpw_sek"
)

var ErrLoginMissingSessionCookie = bridgev2.RespError{
	ErrCode:        "FI.MAU.ZALO.MISSING_SESSION_COOKIE",
	Err:            "Missing zpw_sek session cookie",
	StatusCode:     400,
	LoginErrorKind: mautrix.LoginErrorKindUserInput,
}

var ErrLoginNetworkNotImplemented = bridgev2.RespError{
	ErrCode:        "FI.MAU.ZALO.NETWORK_NOT_IMPLEMENTED",
	Err:            "Zalo network client is not configured; the cookie was not sent anywhere",
	StatusCode:     501,
	LoginErrorKind: mautrix.LoginErrorKindUnsupported,
}

var loginFlows = []bridgev2.LoginFlow{{
	Name:        msgFlowQRName.Message(),
	Description: msgFlowQRDescription.Message(),
	ID:          LoginFlowIDQR,
}}

func (z *ZaloConnector) GetLoginFlows() []bridgev2.LoginFlow {
	return loginFlows
}

func (z *ZaloConnector) CreateLogin(ctx context.Context, user *bridgev2.User, flowID string) (bridgev2.LoginProcess, error) {
	if flowID == LoginFlowIDQR {
		return &qrLogin{User: user, Main: z}, nil
	}
	if flowID != LoginFlowIDCookies {
		return nil, bridgev2.ErrInvalidLoginFlowID
	}
	return &CookieLogin{User: user, Main: z}, nil
}

// CookieLogin is a compatibility login process for clients that can provide a
// native Zalo PC session cookie. The default login flow uses QR login because
// a browser zpw_sek is not accepted by the PC API in all sessions.
type CookieLogin struct {
	User *bridgev2.User
	Main *ZaloConnector

	// newLogin overrides User.NewLogin in tests.
	newLogin loginCreator
}

// loginCreator stores a new user login; it is bridgev2.User.NewLogin outside tests.
type loginCreator func(context.Context, *database.UserLogin, *bridgev2.NewLoginParams) (*bridgev2.UserLogin, error)

func newLoginFunc(user *bridgev2.User, override loginCreator) loginCreator {
	if override != nil {
		return override
	}
	if user == nil {
		return nil
	}
	return user.NewLogin
}

var (
	_ bridgev2.LoginProcess        = (*CookieLogin)(nil)
	_ bridgev2.LoginProcessCookies = (*CookieLogin)(nil)
)

func cookieLoginStep() *bridgev2.LoginStep {
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeCookies,
		StepID:       LoginStepIDCookies,
		Instructions: msgStepCookiesInstructions.Message(),
		CookiesParams: &bridgev2.LoginCookiesParams{
			URL:               "https://chat.zalo.me",
			WaitForURLPattern: `^https://chat\.zalo\.me(?:/.*)?$`,
			Fields: []bridgev2.LoginCookieField{{
				ID:       SessionCookieName,
				Required: true,
				Sources: []bridgev2.LoginCookieFieldSource{{
					Type:         bridgev2.LoginCookieTypeCookie,
					Name:         SessionCookieName,
					CookieDomain: "chat.zalo.me",
				}},
			}},
		},
	}
}

func (l *CookieLogin) Start(ctx context.Context) (*bridgev2.LoginStep, error) {
	return cookieLoginStep(), nil
}

func (l *CookieLogin) Cancel() {}

func (l *CookieLogin) SubmitCookies(ctx context.Context, cookies map[string]string) (*bridgev2.LoginStep, error) {
	if strings.TrimSpace(cookies[SessionCookieName]) == "" {
		return nil, ErrLoginMissingSessionCookie
	}
	opener := UnimplementedSessionOpener
	if l != nil && l.Main != nil {
		opener = l.Main.opener()
	}
	metadata := &SessionMetadata{ZpwSek: cookies[SessionCookieName]}
	session, err := opener(ctx, metadata)
	if err != nil {
		return nil, loginError(err)
	}
	account, err := session.Account(ctx)
	if err != nil {
		return nil, loginError(err)
	}
	if l == nil {
		return nil, fmt.Errorf("zalo: login is missing the Matrix user")
	}
	return completeLogin(ctx, l.Main, newLoginFunc(l.User, l.newLogin), session, account, cookies)
}

// completeLogin stores a login for an authenticated session. Cookie and QR
// logins both finish here so they refresh the account profile identically.
func completeLogin(ctx context.Context, main *ZaloConnector, create loginCreator, session Session, account RemoteAccount, cookies map[string]string) (*bridgev2.LoginStep, error) {
	row, err := newLoginRow(account, cookies)
	if err != nil {
		return nil, err
	}
	if provider, ok := session.(interface{ SessionMetadata() SessionMetadata }); ok {
		meta := provider.SessionMetadata()
		row.Metadata.(*UserLoginMetadata).SessionMetadata = &meta
	}
	if create == nil {
		return nil, fmt.Errorf("zalo: login is missing the Matrix user")
	}
	ul, err := create(ctx, row, &bridgev2.NewLoginParams{DeleteOnConflict: true})
	if err != nil {
		return nil, err
	}
	// Refresh before connecting: NewLogin merges the stored profile over the
	// fresh row, and the connect-time refresh skips an avatar it already has.
	if err := refreshRemoteProfile(ctx, ul, session, account); err != nil {
		ul.Log.Warn().Str("error", stripQuery(err.Error())).Msg("Failed to refresh Zalo account profile after login")
	}
	connectNewLogin(ul.Bridge.BackgroundCtx, ul.Client)
	startLoginPhoneSync(main, ul.Client)
	name := account.DisplayName
	if name == "" {
		name = account.UserID
	}
	return &bridgev2.LoginStep{
		Type:         bridgev2.LoginStepTypeComplete,
		StepID:       LoginStepIDComplete,
		Instructions: msgStepCompleteInstructions.Render(l10n.Params{"name": name}),
		CompleteParams: &bridgev2.LoginCompleteParams{
			UserLoginID: ul.ID,
			UserLogin:   ul,
		},
	}, nil
}

func loginError(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrNotImplemented) {
		return ErrLoginNetworkNotImplemented.WithInternalError(err)
	}
	return err
}

func newLoginRow(account RemoteAccount, cookies map[string]string) (*database.UserLogin, error) {
	loginID, err := MakeUserLoginID(account.UserID)
	if err != nil {
		return nil, fmt.Errorf("zalo: session user id: %w", err)
	}
	return &database.UserLogin{
		ID:            loginID,
		RemoteName:    account.DisplayName,
		RemoteProfile: statusRemoteProfile(account),
		Metadata: &UserLoginMetadata{
			Cookies:     cloneCookies(cookies),
			UserID:      account.UserID,
			DisplayName: account.DisplayName,
			Phone:       account.Phone,
			AvatarURL:   account.AvatarURL,
		},
	}, nil
}

// remoteAvatarProvider is implemented by liveSession. Keeping the upload here
// preserves the bridge's normal remote-profile refresh path and makes a blank
// or failed avatar fetch unable to erase an existing profile avatar.
type remoteAvatarProvider interface {
	avatarForUpload(context.Context) ([]byte, string, string, error)
}

// refreshRemoteProfile writes the authoritative account name onto the login and
// uploads the account avatar. A failed fetch or an empty MXC URI keeps the
// cached avatar.
func refreshRemoteProfile(ctx context.Context, login *bridgev2.UserLogin, session Session, account RemoteAccount) error {
	if login == nil || login.UserLogin == nil {
		return nil
	}
	applyAccountProfile(login, account)
	provider, ok := session.(remoteAvatarProvider)
	if !ok || login.Bridge == nil || login.Bridge.Bot == nil {
		return saveLoginProfile(ctx, login)
	}
	meta, _ := login.Metadata.(*UserLoginMetadata)
	data, mimeType, fileName, err := provider.avatarForUpload(ctx)
	if err == nil && len(data) == 0 {
		return saveLoginProfile(ctx, login)
	}
	var avatar id.ContentURIString
	if err == nil {
		avatar, _, err = login.Bridge.Bot.UploadMedia(ctx, "", data, fileName, mimeType)
		if err == nil && avatar == "" {
			err = errors.New("zalo: Matrix returned an empty URI for the account avatar")
		}
	}
	if err != nil {
		// Keep the cached MXC, but forget the stored source URL so the
		// connect-time refresh retries instead of treating it as uploaded.
		if meta != nil {
			meta.AvatarURL = ""
		}
		return errors.Join(err, saveLoginProfile(ctx, login))
	}
	login.RemoteProfile.Avatar = avatar
	if meta != nil && account.AvatarURL != "" {
		meta.AvatarURL = account.AvatarURL
	}
	return saveLoginProfile(ctx, login)
}

func applyAccountProfile(login *bridgev2.UserLogin, account RemoteAccount) {
	meta, _ := login.Metadata.(*UserLoginMetadata)
	if account.UserID != "" {
		login.RemoteProfile.Username = account.UserID
	}
	if account.DisplayName != "" {
		login.RemoteName = account.DisplayName
		login.RemoteProfile.Name = account.DisplayName
		if meta != nil {
			meta.DisplayName = account.DisplayName
		}
	}
	if account.Phone != "" {
		login.RemoteProfile.Phone = account.Phone
		if meta != nil {
			meta.Phone = account.Phone
		}
	}
}

func saveLoginProfile(ctx context.Context, login *bridgev2.UserLogin) error {
	if login.Bridge != nil && login.Bridge.DB != nil {
		return login.Save(ctx)
	}
	return nil
}
