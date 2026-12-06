import { ShareInfo, ShareStorage } from './api'
import { Icon } from '../icons'
import { hashFor } from './route'
import { formatBytes } from '../format'

// Storage lists the three numbers a quota is made of, and what is left of it.
function Storage({ s }: { s: ShareStorage }) {
  return (
    <dl className="share-storage">
      <dt>Stored on the network</dt>
      <dd>{formatBytes(s.used)}</dd>
      <dt>Of which previous versions and deleted files</dt>
      <dd>{formatBytes(s.versions)}</dd>
      <dt>Waiting to be uploaded</dt>
      <dd>{formatBytes(s.buffered)}</dd>
      <dt>Available</dt>
      <dd>{formatBytes(s.remaining)}</dd>
    </dl>
  )
}

export function SharesPage({ shares, error }: { shares?: ShareInfo[]; error: string | null }) {
  if (error) return <div className="banner banner-error">{error}</div>
  if (!shares) return <p className="muted">Loading the shares…</p>
  if (shares.length === 0) return <p className="muted">No shares are available to this account.</p>

  return (
    <div className="page">
      <h1 className="page-title">Shares</h1>
      <div className="grid">
        {shares.map((s) => (
          <a key={s.name} className="card share-card" href={hashFor(s.name)}>
            <h2 className="card-title share-title">
              <Icon name="folder" size={22} />
              {s.name}
            </h2>
            {s.remark && <p className="muted">{s.remark}</p>}
            {s.storage && <Storage s={s.storage} />}
            <div className="share-rights">
              {s.rights.read && <span className="flag flag-on">read</span>}
              {s.rights.write && <span className="flag flag-on">write</span>}
              {s.rights.delete && <span className="flag flag-on">delete</span>}
            </div>
          </a>
        ))}
      </div>
    </div>
  )
}
