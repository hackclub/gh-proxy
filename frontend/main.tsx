import {useCallback, useEffect, useState, type ReactNode} from 'react'
import {createRoot} from 'react-dom/client'
import {BaseStyles, Banner, Button, Heading, Label, Link, LinkButton, NavList, UnderlineNav} from '@primer/react'
import {ThemeProvider} from '@primer/react/next'
import {BookIcon, CodeIcon, HeartIcon, MarkGithubIcon, ShieldLockIcon} from '@primer/octicons-react'
import '@primer/primitives/dist/css/functional/themes/light.css'
import '@primer/primitives/dist/css/functional/themes/dark.css'
import '@primer/primitives/dist/css/base/size/size.css'
import '@primer/primitives/dist/css/base/typography/typography.css'
import '@primer/primitives/dist/css/functional/typography/typography.css'
import '@primer/primitives/dist/css/functional/size/size.css'
import '@primer/primitives/dist/css/functional/size/border.css'
import '@primer/primitives/dist/css/functional/size/radius.css'
import '@primer/primitives/dist/css/functional/spacing/space.css'
import '@primer/primitives/dist/css/base/motion/motion.css'
import '@primer/primitives/dist/css/functional/motion/motion.css'
import './styles.css'
import {Admin, type Stats} from './admin'

const page = document.body.dataset.page!
const data = JSON.parse(document.getElementById('page-data')!.textContent!)
const serverContent = document.getElementById('server-content')

// Move the escaped, server-rendered documentation into the shared React layout.
// Its content remains readable without JavaScript and is never parsed as JSX.
function ServerContent() {
  const attach = useCallback((node: HTMLDivElement | null) => {
    if (node && serverContent) {
      serverContent.classList.remove('fallback')
      node.appendChild(serverContent)
    }
  }, [])
  return <div ref={attach} />
}

function Stat({label, value}: {label: string; value: ReactNode}) {
  return <div className="stat"><span className="muted">{label}</span><strong>{value}</strong></div>
}

function Home() {
  return <div className="home-layout">
    <div className="prose">
      <Heading as="h1">Donate your GitHub token</Heading>
      <p className="lead muted">Help Hack Club projects do more with the GitHub public API.</p>
      <p>I'm working on various projects that use the GitHub public API to answer questions like:</p>
      <ul><li>Which projects from Summer of Making got the most GitHub stars?</li><li>How many people have their Hackatime stats embedded in their GitHub README?</li></ul>
      <p>Your donated token helps these projects make more API requests to GitHub faster, by sharing the capacity of our community.</p>
      <Banner variant="info" title="Read-only access" description="GitHub will ask for permission to read your public profile. This gives us no access to private repositories and no permission to edit anything." />
      <form className="donate-form" method="post" action="/auth/github" data-turbo="false"><Button type="submit" variant="primary" size="large" leadingVisual={MarkGithubIcon}>Donate token</Button></form>
      <p>Thank you!<br />— Zach</p>
    </div>
    <aside className="community panel" aria-labelledby="community-title">
      <div className="panel-heading"><HeartIcon /><Heading as="h2" id="community-title">Powered by the community</Heading></div>
      <div className="panel-body">
        <p><strong>{Number(data.Donors).toLocaleString()} Hack Clubbers</strong> have donated GitHub tokens so far.</p>
        {data.LastUser && <p className="muted">Most recently, <Link href={data.LastURL}>@{data.LastUser}</Link>{data.LastAgo && ` (${data.LastAgo})`}.</p>}
        <div className="home-stats">
          <Stat value={data.TotalRequests} label="Total requests" />
          <Stat value={data.Requests7Days} label={`7-day requests (${data.Requests7DaysLabel})`} />
          <Stat value={data.Requests24Hours} label={`24-hour requests (${data.Requests24HoursLabel})`} />
          <Stat value={data.AvgLatency} label="Average response time (24h)" />
        </div>
        <LinkButton href="/docs" leadingVisual={BookIcon} block>View API documentation</LinkButton>
      </div>
    </aside>
  </div>
}

function Docs() {
  const sections = Array.from(serverContent?.querySelectorAll('h2[id]') || [])
  return <div className="docs-layout">
    <aside className="docs-sidebar"><NavList aria-label="Documentation sections">
      <NavList.Group><NavList.GroupHeading>On this page</NavList.GroupHeading>
        {sections.map(section => <NavList.Item key={section.id} href={`#${section.id}`}>{section.textContent}</NavList.Item>)}
      </NavList.Group>
      <NavList.Divider />
      <NavList.Item href="/openapi.json">OpenAPI specification</NavList.Item>
      <NavList.Item href="/llms.txt">Agent site map</NavList.Item>
    </NavList></aside>
    <article className="docs-content"><ServerContent /></article>
  </div>
}

function KeyCreated() {
  const [copy, setCopy] = useState('Copy API key')
  async function copyKey() {
    try { await navigator.clipboard.writeText(data.Key); setCopy('Copied') }
    catch { setCopy('Select and copy the key below') }
  }
  return <div className="narrow prose">
    <Heading as="h1">API key created</Heading>
    <p>Created key for <strong>{data.Username}/{data.App}</strong> on <strong>{data.Machine}</strong>.</p>
    <Banner variant="warning" title="Copy your key now" description="This is the only time you can view the complete API key. Store it somewhere secure before leaving this page." />
    <pre tabIndex={0}>{data.Key}</pre>
    <div className="actions"><Button onClick={copyKey}>{copy}</Button><LinkButton href="/admin">Back to admin</LinkButton></div>
    <span className="sr-only" role="status">{copy === 'Copied' ? 'API key copied to clipboard' : ''}</span>
  </div>
}

function App() {
  useEffect(() => {
    if (['index', 'admin', 'key-created'].includes(page)) serverContent?.remove()
  }, [])
  return <ThemeProvider colorMode="auto" dayScheme="light" nightScheme="dark"><BaseStyles>
    <a className="skip-link" href="#main">Skip to content</a>
    <header className="site-header">
      <div className="header-inner"><Link href="/" className="brand"><MarkGithubIcon size={28} /><span>Hack Club <span className="muted">/</span> <strong>gh-proxy</strong></span></Link><Label>GitHub API proxy</Label></div>
      <div className="nav-inner"><UnderlineNav aria-label="Main navigation">
        <UnderlineNav.Item href="/" icon={HeartIcon} aria-current={page === 'index' ? 'page' : undefined}>Donate a token</UnderlineNav.Item>
        <UnderlineNav.Item href="/docs" icon={BookIcon} aria-current={page === 'docs' ? 'page' : undefined}>API documentation</UnderlineNav.Item>
        <UnderlineNav.Item href="/admin" icon={ShieldLockIcon} aria-current={['admin','key-created'].includes(page) ? 'page' : undefined}>Administration</UnderlineNav.Item>
      </UnderlineNav></div>
    </header>
    <main id="main" tabIndex={-1} className={`page page-${page}`}>
      {page === 'index' ? <Home /> : page === 'admin' ? <Admin initial={data as Stats} /> : page === 'docs' ? <Docs /> : page === 'key-created' ? <KeyCreated /> : <div className="narrow"><ServerContent /></div>}
    </main>
    <footer className="site-footer"><span><CodeIcon /> gh-proxy</span><Link href="/docs">API documentation</Link><Link href="/openapi.json">OpenAPI</Link><Link href="/llms.txt">llms.txt</Link></footer>
  </BaseStyles></ThemeProvider>
}

createRoot(document.getElementById('app')!).render(<App />)
