// Turning a camera from its live picture: arrows at the picture's edges
// (hold one to keep turning, tap for a small step) and the places the camera
// remembers. Cameras that speak ONVIF and have a motor; only the owner turns.
import { useEffect, useRef, useState } from 'react'
import { api, V1 } from '../lib/api'
import type { Camera } from '../lib/types'
import { Icon } from './icons'
import { Field, MenuButton, Modal, errMsg, useToast } from './ui'
import type { MenuItem } from './ui'

export interface Place { token: string; name: string }
export interface Turning { supported: boolean; why?: string; trouble?: boolean; zoom?: boolean; max_presets?: number; presets: Place[] }

/** What the camera can do (null until known, or when it is not the person's to turn). */
export function useTurning(cam: Camera | null): [Turning | null, (places: Place[]) => void] {
  const [t, setT] = useState<Turning | null>(null)
  const id = cam?.id, can = !!cam && cam.mine && cam.enabled && cam.kind !== 'demo', host = cam?.host
  useEffect(() => {
    setT(null)
    if (!id || !can) return
    let alive = true
    api.get<Turning>(`${V1}/cameras/${id}/ptz`).then(r => { if (alive) setT(r) }).catch(() => {})
    return () => { alive = false }
  }, [id, can, host])
  return [t, places => setT(x => x ? { ...x, presets: places } : x)]
}

const STEP = 400      // a "move" again this often while a button is held (the server stops the camera 1.2 s after the last)
const TAP = 350       // a tap turns at least this long: a shorter turn is hardly seen
const SPEED = 0.6

type Dir = { id: string; x: number; y: number; z: number; icon: string; label: string }
const DIRS: Dir[] = [
  { id: 'up', x: 0, y: 1, z: 0, icon: 'chevron-up', label: 'Turn up' },
  { id: 'left', x: -1, y: 0, z: 0, icon: 'chevron-left', label: 'Turn left' },
  { id: 'right', x: 1, y: 0, z: 0, icon: 'chevron-right', label: 'Turn right' },
  { id: 'down', x: 0, y: -1, z: 0, icon: 'chevron-down', label: 'Turn down' },
]
const ZOOMS: Dir[] = [
  { id: 'in', x: 0, y: 0, z: 1, icon: 'plus', label: 'Zoom in' },
  { id: 'out', x: 0, y: 0, z: -1, icon: 'minus', label: 'Zoom out' },
]

/** The arrows over the live picture. */
export function TurnPad({ id, zoom }: { id: number; zoom?: boolean }) {
  const { toast } = useToast()
  const [held, setHeld] = useState('')
  // one request after another: a "stop" never overtakes the "move" before it
  const line = useRef<Promise<unknown>>(Promise.resolve())
  const run = useRef<{ dir: string; timer: number; since: number; told: boolean } | null>(null)
  const send = (path: string, body?: unknown) => {
    line.current = line.current.then(() => api.post(`${V1}/cameras/${id}/ptz/${path}`, body)).catch(e => {
      if (run.current && !run.current.told) { run.current.told = true; toast(errMsg(e), 'err') }
    })
  }
  const start = (d: Dir) => {
    if (run.current?.dir === d.id) return
    stop(true)
    const move = () => send('move', { x: d.x * SPEED, y: d.y * SPEED, z: d.z * SPEED })
    run.current = { dir: d.id, timer: window.setInterval(move, STEP), since: performance.now(), told: false }
    setHeld(d.id)
    move()
  }
  const stop = (now = false) => {
    const r = run.current
    if (!r) return
    window.clearInterval(r.timer)
    run.current = null
    setHeld('')
    const wait = now ? 0 : Math.max(0, TAP - (performance.now() - r.since))
    window.setTimeout(() => { if (!run.current) send('stop') }, wait)
  }
  useEffect(() => () => { if (run.current) { window.clearInterval(run.current.timer); run.current = null; void api.post(`${V1}/cameras/${id}/ptz/stop`).catch(() => {}) } }, [id])
  const button = (d: Dir) => (
    <button key={d.id} type="button" className={`pic-btn turn-btn turn-${d.id} ${held === d.id ? 'on' : ''}`} title={d.label} aria-label={d.label}
      onPointerDown={e => { if (e.button !== 0) return; e.preventDefault(); try { e.currentTarget.setPointerCapture(e.pointerId) } catch { /* fine without */ } start(d) }}
      onPointerUp={() => stop()} onPointerCancel={() => stop()} onLostPointerCapture={() => stop()}
      onKeyDown={e => { if ((e.key === ' ' || e.key === 'Enter') && !e.repeat) { e.preventDefault(); start(d) } }}
      onKeyUp={e => { if (e.key === ' ' || e.key === 'Enter') { e.preventDefault(); stop() } }}
      onBlur={() => stop()} onContextMenu={e => e.preventDefault()}>
      <Icon name={d.icon} size={20} />
    </button>
  )
  return <div className="turn-pad">{DIRS.map(button)}{zoom && <div className="turn-zoom">{ZOOMS.map(button)}</div>}</div>
}

/** The places the camera remembers: go to one, save the view it has now, forget one. */
export function Places({ id, turning, onPlaces }: { id: number; turning: Turning; onPlaces: (p: Place[]) => void }) {
  const { toast } = useToast()
  const [saving, setSaving] = useState(false)
  const [name, setName] = useState('')
  const [busy, setBusy] = useState(false)
  const places = turning.presets
  const full = !!turning.max_presets && places.length >= turning.max_presets
  const go = (p: Place) => api.post(`${V1}/cameras/${id}/ptz/presets/${encodeURIComponent(p.token)}/go`).then(() => toast(`Turning to ${p.name}`)).catch(e => toast(errMsg(e), 'err'))
  const remove = (p: Place) => api.del<{ presets: Place[] }>(`${V1}/cameras/${id}/ptz/presets/${encodeURIComponent(p.token)}`).then(r => { onPlaces(r.presets); toast(`${p.name} removed`) }).catch(e => toast(errMsg(e), 'err'))
  const save = async () => {
    if (!name.trim()) return
    setBusy(true)
    try {
      const r = await api.post<{ presets: Place[] }>(`${V1}/cameras/${id}/ptz/presets`, { name: name.trim() })
      onPlaces(r.presets); setSaving(false); setName(''); toast('Saved')
    } catch (e) { toast(errMsg(e), 'err') } finally { setBusy(false) }
  }
  const items = (): MenuItem[] => [
    { heading: 'Turn to' },
    ...(places.length ? places.map((p): MenuItem => ({ label: p.name, icon: 'bookmark', onSelect: () => { void go(p) } })) : [{ label: 'No places saved yet', disabled: true } as MenuItem]),
    'sep',
    { label: 'Save this view…', icon: 'plus', disabled: full, hint: full ? `${turning.max_presets} at most` : undefined, onSelect: () => setSaving(true) },
    ...(places.length ? [{ label: 'Remove a place', icon: 'trash', submenu: places.map((p): MenuItem => ({ label: p.name, danger: true, onSelect: () => { void remove(p) } })) } as MenuItem] : []),
  ]
  return (
    <>
      <MenuButton items={items} className="btn ghost sm icon-only" label="Places the camera remembers" align="right"><Icon name="bookmark" size={15} /></MenuButton>
      {saving && (
        <Modal title="Save this view" size="sm" onClose={() => setSaving(false)} footer={<>
          <button type="button" className="btn" onClick={() => setSaving(false)}>Cancel</button>
          <button type="button" className="btn primary" disabled={busy || !name.trim()} onClick={save}>Save</button>
        </>}>
          <form onSubmit={e => { e.preventDefault(); void save() }}>
            <Field label="Name" help="The camera remembers where it looks now, and turns back there when you pick this name."><input autoFocus value={name} maxLength={40} placeholder="Front door, desk, window…" onChange={e => setName(e.target.value)} /></Field>
          </form>
        </Modal>
      )}
    </>
  )
}
