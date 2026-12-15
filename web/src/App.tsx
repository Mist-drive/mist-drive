import { useEffect, useState } from 'react'
import { Navigate, Route, Routes, useLocation, useNavigate } from 'react-router-dom'
import { logout, getUser, fetchHealth } from './lib/api'
import { ConfirmProvider } from '@shared/components/ConfirmDialog'
import LoadingBar from '@shared/components/LoadingBar'
import Logo from '@shared/components/Logo'
import Login from './pages/Login'
import Files from './pages/Files'
import Admin from './pages/Admin'
import Settings from './pages/Settings'
import Trash from './pages/Trash'
import { useTranslation } from '@shared/lib/i18n'

function Background() {
  return (
    <div className="background" aria-hidden>
      <div className="gradient gradient-1" />
      <div className="gradient gradient-2" />
      <div className="gradient gradient-3" />
    </div>
  )
}

function Nav({ version }: { version: string }) {
  const { t } = useTranslation()
  const u = getUser()
  const nav = useNavigate()
  const loc = useLocation()
  if (!u) return null
  const activeStyle = { color: 'var(--text-primary)' }
  return (
    <div className="navbar">
      <Logo version={version || undefined} />
      <a href="/files" style={loc.pathname.startsWith('/files') ? activeStyle : undefined}>{t('nav.files')}</a>
      <a href="/trash" style={loc.pathname.startsWith('/trash') ? activeStyle : undefined}>{t('nav.trash')}</a>
      {u.role === 'admin' && (
        <a href="/admin" style={loc.pathname.startsWith('/admin') ? activeStyle : undefined}>{t('nav.admin')}</a>
      )}
      <a href="/settings" style={loc.pathname.startsWith('/settings') ? activeStyle : undefined}>{t('nav.settings')}</a>
      <div className="spacer" />
      <span className="muted">{u.login}</span>
      <button className="ghost" onClick={() => { void logout().then(() => nav('/login')) }}>{t('nav.logout')}</button>
    </div>
  )
}

function Protected({ children }: { children: React.ReactNode }) {
  if (!getUser()) return <Navigate to="/login" replace />
  return <>{children}</>
}

export default function App() {
  const [version, setVersion] = useState('')
  useEffect(() => {
    fetchHealth().then(h => setVersion(h.version))
  }, [])
  return (
    <ConfirmProvider>
      <div className="app">
        <LoadingBar />
        <Background />
        <Nav version={version} />
        <div className="layout">
          <Routes>
            <Route path="/login" element={<Login version={version || undefined} />} />
            <Route path="/files" element={<Protected><Files /></Protected>} />
            <Route path="/trash" element={<Protected><Trash /></Protected>} />
            <Route path="/admin" element={<Protected><Admin /></Protected>} />
            <Route path="/settings" element={<Protected><Settings /></Protected>} />
            <Route path="*" element={<Navigate to="/files" replace />} />
          </Routes>
        </div>
      </div>
    </ConfirmProvider>
  )
}
