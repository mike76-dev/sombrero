import { FormEvent, useEffect, useMemo, useRef, useState } from 'react'
import { Settings, TaxInfo, describe, signup, tax } from './api'
import { countries, countryName } from '../countries'
import { formatBytes, formatMoney } from '../format'
import { href, pathFor } from './route'

export function SignupPage({ config }: { config: Settings }) {
  const [email, setEmail] = useState('')
  const [password, setPassword] = useState('')
  const [repeat, setRepeat] = useState('')
  const [plan, setPlan] = useState(config.plans[0]?.key ?? '')
  const chosenPlan = config.plans.find((p) => p.key === plan)
  const [handle, setHandle] = useState('')
  const [billingName, setBillingName] = useState('')
  const [billingAddress, setBillingAddress] = useState('')
  const [country, setCountry] = useState('')
  const [taxID, setTaxID] = useState('')
  const [accepted, setAccepted] = useState(false)
  const [startNow, setStartNow] = useState(false)
  const [busy, setBusy] = useState(false)
  const [done, setDone] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const list = useMemo(countries, [])

  // The tax on the prices follows the country and whether a tax ID is given.
  const [taxInfo, setTaxInfo] = useState<TaxInfo | null>(null)
  const business = taxID.trim() !== ''
  useEffect(() => {
    if (!country) {
      setTaxInfo(null)
      return
    }
    let stale = false
    tax(country, business ? 'given' : '')
      .then((t) => {
        if (!stale) setTaxInfo(t)
      })
      .catch(() => setTaxInfo(null))
    return () => {
      stale = true
    }
  }, [country, business])

  // The browser reports what is missing or malformed on submit; the two checks
  // it cannot make on its own are handed to it as custom validity.
  const short = password !== '' && password.length < 8
  const mismatch = repeat !== '' && repeat !== password
  const badHandle = handle !== '' && !/^[a-z0-9]{3,20}$/.test(handle)
  const passwordRef = useRef<HTMLInputElement>(null)
  const repeatRef = useRef<HTMLInputElement>(null)
  const handleRef = useRef<HTMLInputElement>(null)
  useEffect(() => {
    passwordRef.current?.setCustomValidity(short ? 'The password needs at least 8 characters.' : '')
    repeatRef.current?.setCustomValidity(mismatch ? 'The passwords do not match.' : '')
    handleRef.current?.setCustomValidity(badHandle ? 'A handle is 3 to 20 lower-case letters and digits.' : '')
  }, [short, mismatch, badHandle])

  if (!config.signup) {
    return (
      <div className="renter-form">
        <p>The service does not accept new renters at present.</p>
        <div className="renter-links">
          <a {...href({ page: 'login' })}>Log in</a>
        </div>
      </div>
    )
  }

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    if (password !== repeat) {
      setError('The passwords do not match.')
      return
    }
    setBusy(true)
    setError(null)
    try {
      await signup({ email: email.trim(), password, plan, handle: handle.trim(), billingName: billingName.trim(), billingAddress: billingAddress.trim(), country, taxID: taxID.trim(), acceptTerms: accepted })
      setDone(true)
    } catch (err) {
      setError(describe(err))
    } finally {
      setBusy(false)
    }
  }

  if (done) {
    return (
      <div className="renter-form">
        <div className="banner banner-success">A message with a confirmation link has been sent to {email.trim()}. The link is valid for 24 hours.</div>
        <p className="muted">The first invoice is issued after the confirmation. The subscription begins once it is paid.</p>
      </div>
    )
  }

  return (
    <form className="renter-form" onSubmit={submit}>
      <p className="muted">Sign up for a subscription. The first month is invoiced after the e-mail address is confirmed, and the subscription begins once the invoice is paid.</p>

      <div className="field">
        <span className="field-label">Plan</span>
        <div className="renter-plans">
          {config.plans.map((p) => (
            <label key={p.key} className="renter-plan">
              <input type="radio" name="plan" value={p.key} checked={plan === p.key} onChange={() => setPlan(p.key)} />
              <span className="renter-plan-name">{p.name}</span>
              <span className="renter-plan-price">{formatMoney(p.price, config.currency)} per month</span>
              <span className="renter-plan-limits muted">
                {formatBytes(p.quotaBytes)}, {p.maxWorkgroups === 1 ? 'one workgroup' : `up to ${p.maxWorkgroups} workgroups`}, {p.maxMembers === 1 ? 'one member' : `up to ${p.maxMembers} members`}
              </span>
            </label>
          ))}
        </div>
        {taxInfo && (
          <span className="muted field-hint">
            {taxInfo.rate > 0
              ? `For ${countryName(country)}, ${(taxInfo.rate / 100).toLocaleString(undefined, { maximumFractionDigits: 2 })} % tax is added: ${chosenPlan ? `${chosenPlan.name} costs ${formatMoney(chosenPlan.price + Math.floor((chosenPlan.price * taxInfo.rate + 5000) / 10000), config.currency)} per month including tax.` : ''}`
              : `No tax is added for ${countryName(country)}.${taxInfo.note ? ' ' + taxInfo.note : ''}`}
          </span>
        )}
      </div>

      <div className="renter-grid">
        <label className="field">
          <span className="field-label">E-mail address</span>
          <input type="email" name="email" value={email} onChange={(e) => setEmail(e.target.value)} autoComplete="email" required />
          <span className="muted field-hint">The login to the renter area; invoices are sent to this address.</span>
        </label>
        <label className="field">
          <span className="field-label">Handle</span>
          <input ref={handleRef} type="text" name="handle" value={handle} onChange={(e) => setHandle(e.target.value.toLowerCase())} autoComplete="off" aria-invalid={badHandle || undefined} required />
          {badHandle ? (
            <span className="field-error">3 to 20 lower-case letters and digits.</span>
          ) : (
            <span className="muted field-hint">3 to 20 lower-case letters and digits. The workgroups are named after it, and members log in with it.</span>
          )}
        </label>
        <label className="field">
          <span className="field-label">Password</span>
          <input ref={passwordRef} type="password" name="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="new-password" aria-invalid={short || undefined} required />
          <span className={short ? 'field-error' : 'muted field-hint'}>At least 8 characters.</span>
        </label>
        <label className="field">
          <span className="field-label">Repeat the password</span>
          <input ref={repeatRef} type="password" name="repeat" value={repeat} onChange={(e) => setRepeat(e.target.value)} autoComplete="new-password" aria-invalid={mismatch || undefined} required />
          {mismatch && <span className="field-error">The passwords do not match.</span>}
        </label>
      </div>

      <div className="renter-grid">
        <label className="field">
          <span className="field-label">Billing name</span>
          <input type="text" name="billingName" value={billingName} onChange={(e) => setBillingName(e.target.value)} autoComplete="organization" required />
          <span className="muted field-hint">The person or company the invoices are made out to.</span>
        </label>
        <label className="field">
          <span className="field-label">Country</span>
          <select name="country" value={country} onChange={(e) => setCountry(e.target.value)} autoComplete="country" required>
            <option value="">Select a country</option>
            {list.map((c) => (
              <option key={c.code} value={c.code}>
                {c.name}
              </option>
            ))}
          </select>
        </label>
        <label className="field">
          <span className="field-label">Billing address</span>
          <textarea name="billingAddress" value={billingAddress} onChange={(e) => setBillingAddress(e.target.value)} autoComplete="street-address" rows={3} required />
        </label>
        <label className="field">
          <span className="field-label">Tax ID</span>
          <input type="text" name="taxID" value={taxID} onChange={(e) => setTaxID(e.target.value)} autoComplete="off" />
          <span className="muted field-hint">For businesses; otherwise left empty.</span>
        </label>
      </div>

      <label className="checkbox">
        <input type="checkbox" checked={accepted} onChange={(e) => setAccepted(e.target.checked)} required />
        <span>
          I accept the{' '}
          <a href={pathFor({ page: 'terms' })} target="_blank" rel="noopener">
            terms of service
          </a>
          {config.termsVersion ? ` (version ${config.termsVersion})` : ''}.
        </span>
      </label>

      <label className="checkbox">
        <input type="checkbox" checked={startNow} onChange={(e) => setStartNow(e.target.checked)} required />
        <span>
          I request that the service begins as soon as the first invoice is paid, before the withdrawal period ends. I am aware that, if I withdraw,
          I pay for the days the service was provided.
        </span>
      </label>

      {error && <div className="banner banner-error">{error}</div>}
      <button className="btn btn-primary" type="submit" disabled={busy}>
        Sign up
      </button>
      <div className="renter-links">
        <a {...href({ page: 'login' })}>Log in instead</a>
      </div>
    </form>
  )
}
