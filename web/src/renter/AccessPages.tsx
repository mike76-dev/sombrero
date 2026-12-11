import { FormEvent, useEffect, useState } from 'react'
import { Account, PortalError, describe, login, requestReset, resend, setPassword, terms, verify } from './api'
import { href, navigate } from './route'

export function LoginPage({ notice, signup, onLogin }: { notice?: string; signup: boolean; onLogin: (account: Account) => void }) {
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError(null)
    try {
      onLogin(await login(email.trim(), password))
    } catch (err) {
      if (err instanceof PortalError && err.status === 401) setError('The login failed. Please check the e-mail address and the password.')
      else setError(describe(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form className="renter-form" onSubmit={submit}>
      <p className="muted">Log in to the renter area with the e-mail address of your subscription.</p>
      {notice && <div className="banner banner-success">{notice}</div>}
      <label className="field">
        <span className="field-label">E-mail address</span>
        <input type="email" name="email" value={email} onChange={(e) => setEmail(e.target.value)} autoComplete="email" required />
      </label>
      <label className="field">
        <span className="field-label">Password</span>
        <input type="password" name="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="current-password" required />
      </label>
      {error && <div className="banner banner-error">{error}</div>}
      <button className="btn btn-primary" type="submit" disabled={busy || !email.trim() || !password}>
        Log in
      </button>
      <div className="renter-links">
        <a {...href({ page: 'reset' })}>Forgotten password</a>
        {signup && <a {...href({ page: 'signup' })}>Sign up</a>}
      </div>
    </form>
  )
}

// VerifyPage takes the token from the verification link the mail carried.
export function VerifyPage({ token, onVerified }: { token: string; onVerified: (account: Account) => void }) {
  const [error, setError] = useState<string | null>(null)
  const [email, setEmail] = useState('')
  const [sent, setSent] = useState(false)

  useEffect(() => {
    verify(token)
      .then((account) => {
        onVerified(account)
        navigate({ page: 'home' })
      })
      .catch((e) => setError(describe(e)))
  }, [token, onVerified])

  const again = async (e: FormEvent) => {
    e.preventDefault()
    await resend(email.trim()).catch(() => undefined)
    setSent(true)
  }

  if (!error) return <p className="muted">Confirming your e-mail address…</p>
  return (
    <form className="renter-form" onSubmit={again}>
      <div className="banner banner-error">{error}</div>
      <p className="muted">A confirmation link is valid for 24 hours and for a single use. Please enter the e-mail address to receive a new one.</p>
      {sent ? (
        <div className="banner banner-success">If the address is registered and not yet confirmed, a new link has been sent.</div>
      ) : (
        <>
          <label className="field">
            <span className="field-label">E-mail address</span>
            <input type="email" name="email" value={email} onChange={(e) => setEmail(e.target.value)} autoComplete="email" required />
          </label>
          <button className="btn btn-primary" type="submit" disabled={!email.trim()}>
            Send a new link
          </button>
        </>
      )}
      <div className="renter-links">
        <a {...href({ page: 'login' })}>Log in</a>
      </div>
    </form>
  )
}

// ResetPage asks for the address a reset link goes to.
export function ResetPage() {
  const [email, setEmail] = useState('')
  const [busy, setBusy] = useState(false)
  const [sent, setSent] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError(null)
    try {
      await requestReset(email.trim())
      setSent(true)
    } catch (err) {
      setError(describe(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form className="renter-form" onSubmit={submit}>
      <p className="muted">Please enter the e-mail address of your subscription. A link to set a new password is sent to it.</p>
      {sent ? (
        <div className="banner banner-success">If the address is registered, a link has been sent. It is valid for one hour.</div>
      ) : (
        <>
          <label className="field">
            <span className="field-label">E-mail address</span>
            <input type="email" name="email" value={email} onChange={(e) => setEmail(e.target.value)} autoComplete="email" required />
          </label>
          {error && <div className="banner banner-error">{error}</div>}
          <button className="btn btn-primary" type="submit" disabled={busy || !email.trim()}>
            Send the link
          </button>
        </>
      )}
      <div className="renter-links">
        <a {...href({ page: 'login' })}>Log in</a>
      </div>
    </form>
  )
}

// TermsPage shows the terms of service the operator published, as their HTML.
export function TermsPage({ version }: { version?: string }) {
  const [html, setHtml] = useState<string | null>(null)
  const [error, setError] = useState<string | null>(null)

  useEffect(() => {
    terms()
      .then(setHtml)
      .catch((e) => setError(describe(e)))
  }, [])

  return (
    <div className="renter-form">
      <h2 className="card-title">Terms of service{version ? ` (version ${version})` : ''}</h2>
      {error ? <p className="muted">{error}</p> : html === null ? <p className="muted">Loading…</p> : <div className="renter-terms" dangerouslySetInnerHTML={{ __html: html }} />}
      <div className="renter-links">
        <a {...href({ page: 'home' })}>Renter area</a>
      </div>
    </div>
  )
}

// NewPasswordPage takes the token from the reset link the mail carried.
export function NewPasswordPage({ token }: { token: string }) {
  const [password, setNew] = useState('')
  const [repeat, setRepeat] = useState('')
  const [busy, setBusy] = useState(false)
  const [done, setDone] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    if (password !== repeat) {
      setError('The passwords do not match.')
      return
    }
    setBusy(true)
    setError(null)
    try {
      await setPassword(token, password)
      setDone(true)
    } catch (err) {
      setError(describe(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form className="renter-form" onSubmit={submit}>
      {done ? (
        <div className="banner banner-success">The password has been set and can be used to log in.</div>
      ) : (
        <>
          <p className="muted">Please choose a new password for the renter area.</p>
          <label className="field">
            <span className="field-label">New password</span>
            <input type="password" name="password" value={password} onChange={(e) => setNew(e.target.value)} autoComplete="new-password" minLength={8} required />
            <span className="muted field-hint">At least 8 characters.</span>
          </label>
          <label className="field">
            <span className="field-label">Repeat the password</span>
            <input type="password" name="repeat" value={repeat} onChange={(e) => setRepeat(e.target.value)} autoComplete="new-password" required />
          </label>
          {error && <div className="banner banner-error">{error}</div>}
          <button className="btn btn-primary" type="submit" disabled={busy || password.length < 8 || !repeat}>
            Set the password
          </button>
        </>
      )}
      <div className="renter-links">
        <a {...href({ page: 'login' })}>Log in</a>
      </div>
    </form>
  )
}
