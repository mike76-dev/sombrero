import { FormEvent, useCallback, useEffect, useState } from 'react'
import { Account, PortalError, Settings, Workgroup, addMember, createWorkgroup, describe, removeMember, removeWorkgroup, setMemberPassword, workgroups } from './api'

// Workgroups is the renter's workgroups with their members: what the plan
// allows, what exists, and the forms that change it.
export function Workgroups({ account, config, onExpired }: { account: Account; config: Settings; onExpired: () => void }) {
  const [list, setList] = useState<Workgroup[] | null>(null)
  const [error, setError] = useState<string | null>(null)
  const plan = config.plans.find((p) => p.key === account.plan)
  const managing = account.status === 'active' || account.status === 'past_due'

  const load = useCallback(() => {
    workgroups()
      .then(setList)
      .catch((e) => {
        if (e instanceof PortalError && e.status === 401) onExpired()
        else setError(describe(e))
      })
  }, [onExpired])
  useEffect(load, [load, account])

  if (error) return <div className="banner banner-error">{error}</div>
  if (list === null) return <p className="muted">Loading…</p>

  const members = list.reduce((n, wg) => n + wg.members.length, 0)
  return (
    <div className="renter-home">
      {plan && (
        <p className="muted">
          The plan allows {plan.maxWorkgroups === 1 ? 'one workgroup' : `${plan.maxWorkgroups} workgroups`} and{' '}
          {plan.maxMembers === 1 ? 'one member' : `${plan.maxMembers} members`} across them; {list.length} and {members} are in use. Members log in to the library at{' '}
          <a href="/">{location.origin}</a> and connect to the share <span className="mono">{config.share}</span> over SMB with the workgroup as the domain.
        </p>
      )}
      {list.length === 0 && <p className="muted">There is no workgroup yet.</p>}
      {list.map((wg) => (
        <WorkgroupCard key={wg.uuid} wg={wg} managing={managing} onChanged={load} onExpired={onExpired} />
      ))}
      {managing && plan && list.length < plan.maxWorkgroups && <NewWorkgroup handle={account.handle} onCreated={load} onExpired={onExpired} />}
    </div>
  )
}

// failed turns an error of a call into a message, sending an expired session to the login.
function failed(e: unknown, onExpired: () => void): string {
  if (e instanceof PortalError && e.status === 401) onExpired()
  return describe(e)
}

function WorkgroupCard({ wg, managing, onChanged, onExpired }: { wg: Workgroup; managing: boolean; onChanged: () => void; onExpired: () => void }) {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [renaming, setRenaming] = useState<string | null>(null)
  const [newPassword, setNewPassword] = useState('')

  const act = async (f: () => Promise<void>) => {
    setBusy(true)
    setError(null)
    try {
      await f()
      onChanged()
    } catch (e) {
      setError(failed(e, onExpired))
    } finally {
      setBusy(false)
    }
  }

  const add = (e: FormEvent) => {
    e.preventDefault()
    act(async () => {
      await addMember(wg.uuid, username.trim(), password)
      setUsername('')
      setPassword('')
    })
  }

  const reset = (e: FormEvent) => {
    e.preventDefault()
    if (!renaming) return
    act(async () => {
      await setMemberPassword(wg.uuid, renaming, newPassword)
      setRenaming(null)
      setNewPassword('')
    })
  }

  return (
    <div className="subcard">
      <div className="row row-spread">
        <div>
          <strong>{wg.name}</strong>
          <div className="mono muted">{wg.uuid}</div>
        </div>
        {managing && (
          <button
            className="btn btn-danger btn-small"
            disabled={busy}
            onClick={() => {
              if (!window.confirm(`Delete the workgroup ${wg.name} with its members and all data stored in it? This cannot be undone.`)) return
              act(() => removeWorkgroup(wg.uuid))
            }}
          >
            Delete
          </button>
        )}
      </div>
      {wg.members.length === 0 ? (
        <p className="muted">No members yet. The first one can be added below; members log in with the workgroup {wg.name} and their username.</p>
      ) : (
        <table className="table">
          <thead>
            <tr>
              <th>Member</th>
              {managing && <th></th>}
            </tr>
          </thead>
          <tbody>
            {wg.members.map((m) => (
              <tr key={m}>
                <td>{m}</td>
                {managing && (
                  <td className="row">
                    <button className="btn btn-small" disabled={busy} onClick={() => setRenaming(renaming === m ? null : m)}>
                      New password
                    </button>
                    <button
                      className="btn btn-small btn-danger"
                      disabled={busy}
                      onClick={() => {
                        if (!window.confirm(`Remove the member ${m}? The files owned by this member are deleted with it.`)) return
                        act(() => removeMember(wg.uuid, m))
                      }}
                    >
                      Remove
                    </button>
                  </td>
                )}
              </tr>
            ))}
          </tbody>
        </table>
      )}
      {managing && renaming && (
        <form className="row row-form" onSubmit={reset}>
          <label className="field">
            <span className="field-label">New password for {renaming}</span>
            <input type="password" name="password" value={newPassword} onChange={(e) => setNewPassword(e.target.value)} autoComplete="new-password" minLength={8} required />
          </label>
          <button className="btn btn-primary" type="submit" disabled={busy || newPassword.length < 8}>
            Set
          </button>
        </form>
      )}
      {managing && (
        <form className="row row-form" onSubmit={add}>
          <label className="field">
            <span className="field-label">Username</span>
            <input type="text" name="username" value={username} onChange={(e) => setUsername(e.target.value.toLowerCase())} autoComplete="off" required />
          </label>
          <label className="field">
            <span className="field-label">Password</span>
            <input type="password" name="password" value={password} onChange={(e) => setPassword(e.target.value)} autoComplete="new-password" minLength={8} required />
          </label>
          <button className="btn btn-primary" type="submit" disabled={busy || !username.trim() || password.length < 8}>
            Add member
          </button>
        </form>
      )}
      {error && <div className="banner banner-error">{error}</div>}
    </div>
  )
}

function NewWorkgroup({ handle, onCreated, onExpired }: { handle: string; onCreated: () => void; onExpired: () => void }) {
  const [suffix, setSuffix] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState<string | null>(null)

  const submit = async (e: FormEvent) => {
    e.preventDefault()
    setBusy(true)
    setError(null)
    try {
      await createWorkgroup(suffix.trim())
      setSuffix('')
      onCreated()
    } catch (err) {
      setError(failed(err, onExpired))
    } finally {
      setBusy(false)
    }
  }

  return (
    <form className="subcard renter-form" onSubmit={submit}>
      <strong>New workgroup</strong>
      <label className="field">
        <span className="field-label">Name</span>
        <div className="row">
          <span className="mono">{handle}-</span>
          <input type="text" name="suffix" value={suffix} onChange={(e) => setSuffix(e.target.value.toLowerCase())} pattern="[a-z0-9]{1,20}" autoComplete="off" required />
        </div>
        <span className="muted field-hint">1 to 20 lower-case letters and digits after the hyphen.</span>
      </label>
      {error && <div className="banner banner-error">{error}</div>}
      <button className="btn btn-primary" type="submit" disabled={busy || !suffix.trim()}>
        Create
      </button>
    </form>
  )
}
