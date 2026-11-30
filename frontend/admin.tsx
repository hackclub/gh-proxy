import {useEffect, useState} from 'react'
import {Banner, Button, FormControl, Heading, Label, ProgressBar, Spinner, TextInput} from '@primer/react'
import {KeyIcon, PlusIcon, PulseIcon} from '@primer/octicons-react'

export type Stats = {
  totalRequests: string; cacheHitRate: string; today: string; avgLatency: string; activeTokens: number
  coreRateRemaining: number; coreRateLimit: number; coreRateTracked: number; coreRateResetUnix: number; coreRateUpdatedUnix: number
  csrf: string
}
type APIKey = {id: string; display: string; rate_limit: number; total: number; hit_rate: number; last_used: string | null; disabled: boolean}
type Activity = {display: string; method: string; path: string; status?: number; created_at: string}
type Usage = Record<string, {day: string; c: number}[]>
const number = (value: number) => Number(value || 0).toLocaleString()
function ago(ts: string | number) {
  const seconds = Math.max(1, Math.floor((Date.now() - new Date(ts).getTime()) / 1000))
  if (seconds < 60) return `${seconds}s ago`
  if (seconds < 3600) return `${Math.floor(seconds / 60)}m ago`
  if (seconds < 86400) return `${Math.floor(seconds / 3600)}h ago`
  return `${Math.floor(seconds / 86400)}d ago`
}
async function getJSON(path: string, signal: AbortSignal) {
  const response = await fetch(path, {signal, cache: 'no-store'})
  if (!response.ok) throw new Error(`Could not load ${path}`)
  return response.json()
}
function Sparkline({points}: {points: number[]}) {
  if (!points.length) return <span className="muted">No usage</span>
  const max = Math.max(1, ...points)
  const d = points.map((v, i) => `${i ? 'L' : 'M'}${2 + i * 66 / Math.max(1, points.length - 1)},${22 - v / max * 20}`).join(' ')
  return <svg width="70" height="24" viewBox="0 0 70 24" role="img" aria-label={`Daily requests, oldest to newest: ${points.join(', ')}`}><path d={d} fill="none" stroke="var(--fgColor-accent)" strokeWidth="1.5" /></svg>
}

export function Admin({initial}: {initial: Stats}) {
  const [stats, setStats] = useState(initial)
  const [keys, setKeys] = useState<APIKey[] | null>(null)
  const [usage, setUsage] = useState<Usage>({})
  const [recent, setRecent] = useState<(Activity | string)[]>([])
  const [keysError, setKeysError] = useState(false)
  const [recentError, setRecentError] = useState(false)
  const [connected, setConnected] = useState(false)
  const [retry, setRetry] = useState(0)
  const [, tick] = useState(0)

  useEffect(() => {
    const controller = new AbortController()
    const signal = controller.signal
    let socket: WebSocket
    let reconnect: ReturnType<typeof setTimeout>
    let refreshing = false
    let lastRefresh = 0
    async function refreshKeys() {
      if (refreshing) return
      refreshing = true
      lastRefresh = Date.now()
      try {
        const [keys, usage] = await Promise.all([getJSON('/admin/keys.json', signal), getJSON('/admin/keys_usage.json', signal)])
        setKeys(keys || []); setUsage(usage || {}); setKeysError(false)
      } catch { if (!signal.aborted) setKeysError(true) }
      finally { refreshing = false }
    }
    let pending: (Activity | string)[] = []
    let loaded = false
    // Merge live events arriving during the initial request, rather than losing them.
    getJSON('/admin/recent.json', signal).then(rows => {
      if (signal.aborted) return
      setRecent([...pending, ...(rows || [])].slice(0, 1000)); setRecentError(false); loaded = true
    }).catch(() => { if (!signal.aborted) { setRecentError(true); loaded = true; setRecent(pending) } })
    function connect() {
      socket = new WebSocket(`${location.protocol === 'https:' ? 'wss:' : 'ws:'}//${location.host}/admin/ws`)
      socket.onopen = () => setConnected(true)
      socket.onmessage = event => {
        let msg
        try { msg = JSON.parse(event.data) } catch { return }
        if (msg.type === 'stats') {
          setStats(previous => ({...previous, ...msg.data}))
          if (Date.now() - lastRefresh >= 5000) void refreshKeys()
        } else if (msg.type === 'recent') {
          if (!loaded) pending = [msg.data, ...pending].slice(0, 1000)
          else setRecent(previous => [msg.data, ...previous].slice(0, 1000))
        }
      }
      socket.onclose = () => {
        setConnected(false)
        if (!signal.aborted) reconnect = setTimeout(connect, 3000)
      }
      socket.onerror = () => socket.close()
    }
    connect()
    void refreshKeys()
    const clock = setInterval(() => tick(value => value + 1), 1000)
    return () => { controller.abort(); clearTimeout(reconnect); clearInterval(clock); socket.close() }
  }, [retry])

  const limit = Number(stats.coreRateLimit || 0)
  const remaining = Number(stats.coreRateRemaining || 0)
  const resetSeconds = Math.ceil((stats.coreRateResetUnix * 1000 - Date.now()) / 1000)
  return <>
    <div className="title-row"><div><Heading as="h1">Administration</Heading><p className="muted">Monitor the token pool and manage access to the proxy.</p></div><Label variant={connected ? 'success' : 'secondary'}>{connected ? 'Live updates connected' : 'Connecting to live updates…'}</Label></div>
    <section aria-label="Usage overview" className="admin-stats panel">
      {[["Total requests", stats.totalRequests], ["Cache hit rate", stats.cacheHitRate], ["Today's requests", stats.today], ["Average latency (24h)", stats.avgLatency]].map(([label, value]) => <div className="stat" key={label}><span className="muted">{label}</span><strong>{value}</strong></div>)}
      <div className="capacity"><div className="capacity-title"><span>Active donated tokens</span><strong>{number(stats.activeTokens)}</strong></div><p className="muted">Estimated core API capacity</p>
        <ProgressBar progress={limit ? Math.min(100, Math.max(0, remaining / limit * 100)) : 0} aria-label={`${number(remaining)} of ${number(limit)} core API requests remaining`} />
        <div className="capacity-summary muted"><span>{limit ? `${number(remaining)} / ${number(limit)} requests left` : 'Waiting for rate-limit data'}</span><span>{limit ? resetSeconds > 0 ? `Resets in ${Math.ceil(resetSeconds / 60)}m` : 'Refills hourly' : ''}</span></div>
        <p className="muted small">{stats.coreRateTracked < stats.activeTokens ? `Based on ${number(stats.coreRateTracked)} of ${number(stats.activeTokens)} tokens. ` : ''}{stats.coreRateUpdatedUnix ? `Oldest snapshot ${ago(stats.coreRateUpdatedUnix * 1000)}.` : ''}</p>
      </div>
    </section>

    <section className="section" aria-labelledby="create-key-title"><div className="section-title"><KeyIcon /><Heading as="h2" id="create-key-title">Create an API key</Heading></div>
      <form method="post" action="/admin/apikeys" className="key-form panel">
        <FormControl required><FormControl.Label>Hack Club username</FormControl.Label><TextInput name="hc_username" autoComplete="off" block /></FormControl>
        <FormControl required><FormControl.Label>App name</FormControl.Label><TextInput name="app_name" block /></FormControl>
        <FormControl required><FormControl.Label>Machine</FormControl.Label><TextInput name="machine" block /></FormControl>
        <FormControl><FormControl.Label>Requests per second</FormControl.Label><TextInput name="rate_limit" type="number" min={1} step={1} defaultValue="10" block /></FormControl>
        <input type="hidden" name="csrf" value={initial.csrf} />
        <Button type="submit" variant="primary" leadingVisual={PlusIcon}>Create key</Button>
      </form>
    </section>

    <section className="section" aria-labelledby="keys-title"><Heading as="h2" id="keys-title">API keys</Heading>
      {keysError && <Banner variant="critical" title="API keys could not be loaded" description="Check your connection and try again." primaryAction={<Button onClick={() => setRetry(value => value + 1)}>Retry</Button>} />}
      <div className="table-container panel" tabIndex={0} role="region" aria-label="API key usage"><table><thead><tr>{['Key', 'RPS limit', 'Total requests', 'Cache hit rate', 'Last used', 'Daily (7d)', 'Actions'].map(title => <th scope="col" key={title}>{title}</th>)}</tr></thead>
        <tbody>{keys === null ? <tr><td colSpan={7}>{keysError ? 'Unable to load API keys.' : <><Spinner size="small" /> Loading API keys…</>}</td></tr> : !keys.length ? <tr><td colSpan={7} className="empty">No API keys yet. Create a key above to give a project access.</td></tr> : keys.map(key => <tr key={key.id}>
          <td className="key-display">{key.display}</td><td>{number(key.rate_limit)}</td><td>{number(key.total)}</td><td>{Number(key.hit_rate).toFixed(1)}%</td><td>{key.last_used ? <time dateTime={key.last_used} title={new Date(key.last_used).toLocaleString()}>{ago(key.last_used)}</time> : 'Never'}</td><td><Sparkline points={(usage[key.id] || []).map(point => point.c)} /></td>
          <td>{key.disabled ? <Label>Disabled</Label> : <form method="post" action={`/admin/apikeys/${encodeURIComponent(key.id)}/disable`}><input type="hidden" name="csrf" value={initial.csrf} /><Button type="submit" variant="danger" size="small" aria-label={`Disable ${key.display}`}>Disable</Button></form>}</td>
        </tr>)}</tbody></table></div>
    </section>
    <section className="section" aria-labelledby="recent-title"><div className="section-title"><PulseIcon /><Heading as="h2" id="recent-title">Recent activity</Heading></div>
      {recentError && <Banner variant="warning" title="Activity history could not be loaded" description="New requests will appear when live updates connect." />}
      <ul className="activity-list panel">{recent.length ? recent.map((entry, index) => <li key={index}>{typeof entry === 'string' ? entry : <><Label>{entry.method}</Label><code>{entry.path}</code><span className="muted">{entry.display}</span><time className="muted" dateTime={entry.created_at}>{ago(entry.created_at)}</time></>}</li>) : <li className="muted">No recent requests to show.</li>}</ul>
    </section>
  </>
}
