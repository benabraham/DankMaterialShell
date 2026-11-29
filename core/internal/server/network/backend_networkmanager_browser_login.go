package network

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/duxlabs-dev/dux-shell/core/internal/errdefs"
	"github.com/duxlabs-dev/dux-shell/core/internal/log"
	"github.com/godbus/dbus/v5"
)

var (
	errVPNBrowserLoginCancelled = fmt.Errorf("%w: browser login replaced or cancelled", errVPNLoginCancelled)
	errVPNBrowserLoginTimedOut  = errors.New("login timed out")
	errNoVPNBrowserLoginWaiting = errors.New("no VPN login is waiting")
)

// fork: a browser login owns its timeout so the user can extend it.
const (
	browserLoginTimeout   = 5 * time.Minute
	browserLoginExtension = 5 * time.Minute
	browserLoginMaxWait   = 30 * time.Minute
)

// A cancelled login can need up to 5 s to shut down its redirect server; one
// that never lets go must not block the next login forever.
const browserLoginReleaseTimeout = 10 * time.Second

// browserLoginOwner identifies who started a browser login. FromAgent marks
// logins the secret agent started.
type browserLoginOwner struct {
	UUID           string
	Name           string
	ConnectionPath dbus.ObjectPath
	FromAgent      bool
}

type browserLogin struct {
	owner  browserLoginOwner
	cancel context.CancelCauseFunc
	done   chan struct{}

	mu       sync.Mutex
	timer    *time.Timer
	started  time.Time
	deadline time.Time
	// url and browser reopen the login page; url stays empty when the login
	// runs its own window.
	url     string
	browser string
}

type browserLoginKey struct{}

func (l *browserLogin) canExtend() bool {
	return l.deadline.Before(l.started.Add(browserLoginMaxWait))
}

// vpnConnectCancelled reports whether a connect attempt ended because the user
// or a newer attempt cancelled it, which is not a connection failure.
func vpnConnectCancelled(err error) bool {
	return errors.Is(err, errVPNLoginCancelled) || errors.Is(err, errVPNAuthDialogCancelled) ||
		errors.Is(err, errdefs.ErrSecretPromptCancelled)
}

// runBrowserLogin runs login as the only browser login. It cancels the login
// it replaces and waits for it to release its redirect port or helper process
// before starting. The login times out after browserLoginTimeout unless extended.
func (b *NetworkManagerBackend) runBrowserLogin(
	ctx context.Context,
	owner browserLoginOwner,
	login func(context.Context) (*openConnectAuthResult, error),
) (*openConnectAuthResult, error) {
	loginCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	now := time.Now()
	current := &browserLogin{
		owner:    owner,
		cancel:   cancel,
		done:     make(chan struct{}),
		started:  now,
		deadline: now.Add(browserLoginTimeout),
	}
	current.timer = time.AfterFunc(browserLoginTimeout, func() { cancel(errVPNBrowserLoginTimedOut) })
	defer current.timer.Stop()
	loginCtx = context.WithValue(loginCtx, browserLoginKey{}, current)

	b.browserLoginMu.Lock()
	previous := b.lastBrowserLogin
	b.browserLogin = current
	b.lastBrowserLogin = current
	b.setBrowserLoginState(current)
	b.browserLoginMu.Unlock()
	if b.onStateChange != nil {
		b.onStateChange()
	}

	// A login cancelled while it waits signals done only once the login it
	// replaced has released, or the next one could bind too early.
	released := make(chan struct{})
	if previous == nil {
		close(released)
	} else {
		previous.cancel(errVPNBrowserLoginCancelled)
		go func() {
			timer := time.NewTimer(browserLoginReleaseTimeout)
			defer timer.Stop()
			select {
			case <-previous.done:
			case <-timer.C:
				log.Warnf("[VPN] Previous browser login for %s did not stop in time, starting the new one anyway", previous.owner.UUID)
			}
			close(released)
		}()
	}

	defer func() {
		b.browserLoginMu.Lock()
		owned := b.browserLogin == current
		if owned {
			b.browserLogin = nil
			b.setBrowserLoginState(nil)
		}
		b.browserLoginMu.Unlock()
		if owned && b.onStateChange != nil {
			b.onStateChange()
		}
		go func() {
			<-released
			close(current.done)
		}()
	}()

	select {
	case <-released:
	case <-loginCtx.Done():
	}
	if err := context.Cause(loginCtx); err != nil {
		return nil, err
	}
	result, err := login(loginCtx)
	if errors.Is(context.Cause(loginCtx), errVPNBrowserLoginCancelled) {
		return nil, errVPNBrowserLoginCancelled
	}
	// A save is queued only here, so a login cancelled right after it
	// succeeded can't leave one for a later activation.
	if err == nil && result != nil && result.pendingSave != nil {
		b.pendingVPNSaveMu.Lock()
		b.pendingVPNSave = result.pendingSave
		b.pendingVPNSaveMu.Unlock()
	}
	return result, err
}

// cancelBrowserLogin cancels the current browser login if match accepts its
// owner, without waiting for it to end, and returns that owner. A disconnect
// drops the connecting state first so the ending activation isn't reported as
// a failure.
func (b *NetworkManagerBackend) cancelBrowserLogin(match func(browserLoginOwner) bool, disconnect bool) *browserLoginOwner {
	b.browserLoginMu.Lock()
	login := b.browserLogin
	b.browserLoginMu.Unlock()
	if login == nil || !match(login.owner) {
		return nil
	}
	if disconnect {
		b.stopConnectingVPN(login.owner.UUID)
	}
	log.Infof("[VPN] Cancelling the browser login for %s", login.owner.UUID)
	login.cancel(errVPNBrowserLoginCancelled)
	return &login.owner
}

// cancelBrowserLoginFor cancels the browser login of the VPN uuidOrName refers to.
func (b *NetworkManagerBackend) cancelBrowserLoginFor(uuidOrName string) *browserLoginOwner {
	if uuidOrName == "" {
		return nil
	}
	return b.cancelBrowserLogin(func(o browserLoginOwner) bool {
		// Names aren't unique, so a name that is another profile's UUID means that profile.
		return o.UUID == uuidOrName || (o.Name == uuidOrName && !b.isVPNProfileUUID(uuidOrName))
	}, true)
}

// setBrowserLoginState publishes login, or clears it when nil. The caller
// holds browserLoginMu.
func (b *NetworkManagerBackend) setBrowserLoginState(login *browserLogin) {
	var uuid string
	var deadline int64
	var canExtend, canReopen bool
	if login != nil {
		login.mu.Lock()
		uuid = login.owner.UUID
		deadline = login.deadline.UnixMilli()
		canExtend = login.canExtend()
		canReopen = login.url != ""
		login.mu.Unlock()
	}
	b.stateMutex.Lock()
	b.state.VPNBrowserLoginUuid = uuid
	b.state.VPNBrowserLoginDeadline = deadline
	b.state.VPNBrowserLoginCanExtend = canExtend
	b.state.VPNBrowserLoginCanReopen = canReopen
	b.stateMutex.Unlock()
}

// republishBrowserLogin publishes login again if it is still the current one.
func (b *NetworkManagerBackend) republishBrowserLogin(login *browserLogin) {
	b.browserLoginMu.Lock()
	current := b.browserLogin == login
	if current {
		b.setBrowserLoginState(login)
	}
	b.browserLoginMu.Unlock()
	if current && b.onStateChange != nil {
		b.onStateChange()
	}
}

// browserLoginPageOpened records the page the login in ctx waits on, so the
// user can open it again.
func (b *NetworkManagerBackend) browserLoginPageOpened(ctx context.Context, url, browser string) {
	login, ok := ctx.Value(browserLoginKey{}).(*browserLogin)
	if !ok {
		return
	}
	login.mu.Lock()
	login.url = url
	login.browser = browser
	login.mu.Unlock()
	b.republishBrowserLogin(login)
}

func (b *NetworkManagerBackend) waitingBrowserLogin() (*browserLogin, error) {
	b.browserLoginMu.Lock()
	login := b.browserLogin
	b.browserLoginMu.Unlock()
	if login == nil {
		return nil, errNoVPNBrowserLoginWaiting
	}
	return login, nil
}

// ExtendBrowserLogin gives the waiting login browserLoginExtension more, up to
// browserLoginMaxWait after it started.
func (b *NetworkManagerBackend) ExtendBrowserLogin() error {
	login, err := b.waitingBrowserLogin()
	if err != nil {
		return err
	}
	login.mu.Lock()
	if !login.canExtend() {
		login.mu.Unlock()
		return fmt.Errorf("the login already waits the maximum of %s", browserLoginMaxWait)
	}
	// Stop fails once the timer fired: the login has already timed out.
	if !login.timer.Stop() {
		login.mu.Unlock()
		return errNoVPNBrowserLoginWaiting
	}
	login.deadline = login.deadline.Add(browserLoginExtension)
	if limit := login.started.Add(browserLoginMaxWait); login.deadline.After(limit) {
		login.deadline = limit
	}
	login.timer.Reset(time.Until(login.deadline))
	deadline := login.deadline
	login.mu.Unlock()

	log.Infof("[VPN] Browser login for %s extended until %s", login.owner.UUID, deadline.Format(time.TimeOnly))
	b.republishBrowserLogin(login)
	return nil
}

// ReopenBrowserLogin opens the waiting login's page again.
func (b *NetworkManagerBackend) ReopenBrowserLogin() error {
	login, err := b.waitingBrowserLogin()
	if err != nil {
		return err
	}
	login.mu.Lock()
	url, browser := login.url, login.browser
	login.mu.Unlock()
	if url == "" {
		return errors.New("this login has no page to reopen")
	}
	return openInBrowser(url, browser)
}

func (b *NetworkManagerBackend) isVPNProfileUUID(uuid string) bool {
	b.stateMutex.RLock()
	defer b.stateMutex.RUnlock()
	return slices.ContainsFunc(b.state.VPNProfiles, func(p VPNProfile) bool { return p.UUID == uuid })
}
