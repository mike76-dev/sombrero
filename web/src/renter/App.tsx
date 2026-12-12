import { ReactNode, useCallback, useEffect, useState } from 'react'
import { Account, PortalError, Settings, describe, logout, me, settings } from './api'
import { ThemeButton, useTheme } from '../theme'
import { useRoute } from './route'
import { HomePage, InvoicePage } from './HomePage'
import { LoginPage, NewPasswordPage, ResetPage, TermsPage, VerifyPage } from './AccessPages'
import { SignupPage } from './SignupPage'

// The session the page holds: not known yet, none, or a renter's. The service
// being off is a state of its own, so that the page can say so.
type Session = { state: 'loading' } | { state: 'out'; notice?: string } | { state: 'off' } | { state: 'in'; account: Account }

export default function App() {
  const [theme, toggleTheme] = useTheme()
  const [session, setSession] = useState<Session>({ state: 'loading' })
  const [config, setConfig] = useState<Settings | null>(null)
  const [failure, setFailure] = useState<string | null>(null)
  const route = useRoute()

  useEffect(() => {
    settings()
      .then(setConfig)
      .catch((e) => {
        if (e instanceof PortalError && e.status === 404) setSession({ state: 'off' })
        else setFailure(describe(e))
      })
    me()
      .then((account) => setSession(account ? { state: 'in', account } : { state: 'out' }))
      .catch((e) => {
        if (e instanceof PortalError && e.status === 404) setSession({ state: 'off' })
        else setFailure(describe(e))
      })
  }, [])

  // Whatever call finds the session gone sends the page back to the login.
  const expired = useCallback(() => {
    setSession({ state: 'out', notice: 'The session has expired. Please log in again.' })
  }, [])
  const signedIn = useCallback((account: Account) => setSession({ state: 'in', account }), [])

  // A renter coming back to the tab, from paying elsewhere for one, sees the account as it stands now.
  useEffect(() => {
    if (session.state !== 'in') return
    const refresh = () => {
      if (document.visibilityState !== 'visible') return
      me()
        .then((account) => (account ? signedIn(account) : expired()))
        .catch(() => undefined)
    }
    document.addEventListener('visibilitychange', refresh)
    window.addEventListener('focus', refresh)
    return () => {
      document.removeEventListener('visibilitychange', refresh)
      window.removeEventListener('focus', refresh)
    }
  }, [session.state, signedIn, expired])

  if (failure) {
    return (
      <Frame theme={theme} toggleTheme={toggleTheme}>
        <div className="banner banner-error">The renter area could not be loaded: {failure}</div>
        <p className="muted">Please try again in a minute.</p>
      </Frame>
    )
  }
  if (session.state === 'loading' || (session.state !== 'off' && !config)) return null
  if (session.state === 'off' || !config) {
    return (
      <Frame theme={theme} toggleTheme={toggleTheme}>
        <p>This server does not run the hosted service, so there is no renter area here.</p>
      </Frame>
    )
  }

  // The pages a visitor reaches by a link work whoever is logged in.
  switch (route.page) {
    case 'verify':
      return (
        <Frame theme={theme} toggleTheme={toggleTheme}>
          <VerifyPage token={route.token} onVerified={signedIn} />
        </Frame>
      )
    case 'password':
      return (
        <Frame theme={theme} toggleTheme={toggleTheme}>
          <NewPasswordPage token={route.token} />
        </Frame>
      )
    case 'terms':
      return (
        <Frame theme={theme} toggleTheme={toggleTheme} wide>
          <TermsPage version={config.termsVersion} />
        </Frame>
      )
  }

  if (session.state === 'out') {
    switch (route.page) {
      case 'signup':
        return (
          <Frame theme={theme} toggleTheme={toggleTheme} wide>
            <SignupPage config={config} />
          </Frame>
        )
      case 'reset':
        return (
          <Frame theme={theme} toggleTheme={toggleTheme}>
            <ResetPage />
          </Frame>
        )
      default:
        return (
          <Frame theme={theme} toggleTheme={toggleTheme}>
            <LoginPage notice={session.notice} signup={config.signup} onLogin={signedIn} />
          </Frame>
        )
    }
  }

  const out = () => {
    logout().finally(() => setSession({ state: 'out' }))
  }
  return (
    <Frame theme={theme} toggleTheme={toggleTheme} wide>
      {route.page === 'invoice' ? (
        <InvoicePage number={route.number} account={session.account} config={config} onLogout={out} onExpired={expired} />
      ) : (
        <HomePage account={session.account} config={config} onLogout={out} onExpired={expired} onChange={signedIn} />
      )}
    </Frame>
  )
}

function Frame({ children, theme, toggleTheme, wide }: { children: ReactNode; theme: 'light' | 'dark'; toggleTheme: () => void; wide?: boolean }) {
  return (
    <div className="centered">
      <div className={'centered-card card renter-card' + (wide ? ' renter-card-wide' : '')}>
        <a className="brand" href="/renter/">
          <span className="brand-icon" aria-hidden>
            <img src="/favicon.svg" width="30" height="30" alt="" />
          </span>
          Sombrero
        </a>
        {children}
      </div>
      <div className="centered-footer">
        <a className="source-link" href="/">
          Library
        </a>
        <ThemeButton theme={theme} toggle={toggleTheme} />
      </div>
    </div>
  )
}
