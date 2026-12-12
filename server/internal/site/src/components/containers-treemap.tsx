import { useStore } from "@nanostores/react"
import { getPagePath } from "@nanostores/router"
import { memo, useEffect, useLayoutEffect, useMemo, useRef, useState } from "react"
import { ContainerSheet } from "@/components/containers-table/containers-table"
import { $router, Link } from "@/components/router"
import { Input } from "@/components/ui/input"
import { pb } from "@/lib/api"
import { getContainerGroup } from "@/lib/container-groups"
import { ContainerHealth } from "@/lib/enums"
import { $allSystemsById } from "@/lib/stores"
import { cn, decimalString, formatBytes } from "@/lib/utils"
import type { ContainerRecord, SystemRecord } from "@/types"

type Metric = "memory" | "cpu" | "net"
type Grouping = "project" | "none"

const METRICS: Record<
	Metric,
	{ label: string; area: string; value: (c: ContainerRecord) => number; intensity: (c: ContainerRecord) => number }
> = {
	memory: { label: "Memória", area: "memória", value: (c) => c.memory, intensity: (c) => c.memory / 1024 },
	cpu: { label: "CPU", area: "CPU", value: (c) => c.cpu, intensity: (c) => c.cpu / 25 },
	net: { label: "Rede", area: "rede", value: (c) => c.net, intensity: (c) => Math.log10(1 + c.net) / 7 },
}

const fmtMem = (mb: number) => {
	const f = formatBytes(mb, false, undefined, true)
	return `${decimalString(f.value, f.value >= 10 ? 0 : 1)} ${f.unit}`
}
const fmtNet = (bytes: number) => {
	const f = formatBytes(bytes, true, undefined, false)
	return `${decimalString(f.value, f.value >= 10 ? 0 : 1)} ${f.unit}`
}
const fmtPct = (p: number) => `${decimalString(p, p >= 10 ? 1 : 2)}%`
const fmtMetric = (m: Metric, v: number) => (m === "memory" ? fmtMem(v) : m === "cpu" ? fmtPct(v) : fmtNet(v))

const STOPS: [number, number[]][] = [
	[0, [22, 53, 31]],
	[0.45, [47, 143, 83]],
	[0.75, [201, 146, 47]],
	[1, [209, 69, 61]],
]
function heat(t: number) {
	const x = Math.max(0, Math.min(1, t || 0))
	for (let i = 1; i < STOPS.length; i++) {
		if (x <= STOPS[i][0]) {
			const [a, ca] = STOPS[i - 1]
			const [b, cb] = STOPS[i]
			const k = (x - a) / (b - a)
			return `rgb(${ca.map((v, j) => Math.round(v + (cb[j] - v) * k)).join(",")})`
		}
	}
	return "rgb(209,69,61)"
}

interface Rect<T> {
	item: T
	x: number
	y: number
	w: number
	h: number
}

function squarify<T>(items: { item: T; v: number }[], x0: number, y0: number, w0: number, h0: number): Rect<T>[] {
	const total = items.reduce((s, i) => s + i.v, 0)
	if (!total || w0 <= 0 || h0 <= 0) return []
	let x = x0
	let y = y0
	let w = w0
	let h = h0
	const scale = (w * h) / total
	const nodes = items.map((i) => ({ item: i.item, a: i.v * scale })).sort((p, q) => q.a - p.a)
	const out: Rect<T>[] = []
	const worst = (row: typeof nodes, side: number) => {
		const s = row.reduce((t, n) => t + n.a, 0)
		const mx = Math.max(...row.map((n) => n.a))
		const mn = Math.min(...row.map((n) => n.a))
		return Math.max((side * side * mx) / (s * s), (s * s) / (side * side * mn))
	}
	const layout = (row: typeof nodes) => {
		const s = row.reduce((t, n) => t + n.a, 0)
		if (w >= h) {
			const cw = s / h
			let cy = y
			for (const n of row) {
				const ch = n.a / cw
				out.push({ item: n.item, x, y: cy, w: cw, h: ch })
				cy += ch
			}
			x += cw
			w -= cw
		} else {
			const rh = s / w
			let cx = x
			for (const n of row) {
				const rw = n.a / rh
				out.push({ item: n.item, x: cx, y, w: rw, h: rh })
				cx += rw
			}
			y += rh
			h -= rh
		}
	}
	let row: typeof nodes = []
	for (const n of nodes) {
		const side = Math.min(w, h)
		if (!row.length || worst([...row, n], side) <= worst(row, side)) row.push(n)
		else {
			layout(row)
			row = [n]
		}
	}
	if (row.length) layout(row)
	return out
}

function useContainers() {
	const [data, setData] = useState<ContainerRecord[] | undefined>(undefined)
	useEffect(() => {
		let alive = true
		const fetchData = () =>
			pb
				.collection<ContainerRecord>("containers")
				.getList(0, 2000, { fields: "id,name,image,ports,cpu,memory,net,health,status,system,updated" })
				.then(({ items }) => {
					if (!alive) return
					const last = Math.max(0, ...items.map((i) => i.updated))
					setData(items.filter((i) => last - i.updated < 70_000))
				})
				.catch(() => alive && setData((cur) => cur ?? []))
		fetchData()
		const loadTime = Date.now()
		const unsub = $allSystemsById.listen(() => {
			if (Date.now() - loadTime > 500) fetchData()
		})
		return () => {
			alive = false
			unsub()
		}
	}, [])
	return data
}

function useSize<T extends HTMLElement>() {
	const ref = useRef<T>(null)
	const [size, setSize] = useState({ w: 0, h: 0 })
	useLayoutEffect(() => {
		if (!ref.current) return
		const ro = new ResizeObserver(([e]) => setSize({ w: e.contentRect.width, h: e.contentRect.height }))
		ro.observe(ref.current)
		return () => ro.disconnect()
	}, [])
	return [ref, size] as const
}

function Gauge({ label, value }: { label: string; value: number | undefined }) {
	const v = value ?? 0
	return (
		<div className="flex items-center gap-2 text-xs text-muted-foreground">
			{label}
			<div className="h-1.5 w-20 overflow-hidden rounded-full bg-muted">
				<div
					className="h-full rounded-full"
					style={{ width: `${Math.min(100, v)}%`, background: heat(v / 100 + 0.3) }}
				/>
			</div>
			<span className="min-w-11 text-end font-medium text-foreground tabular-nums">{fmtPct(v)}</span>
		</div>
	)
}

function SystemStrip({ system, count }: { system: SystemRecord; count: number }) {
	const info = system.info
	return (
		<div className="flex flex-wrap items-center gap-x-6 gap-y-2 rounded-lg border bg-card px-4 py-2.5">
			<Link
				href={getPagePath($router, "system", { id: system.id })}
				className="flex items-center gap-2 text-sm text-muted-foreground hover:text-foreground"
			>
				<span
					className={cn(
						"size-2 rounded-full",
						system.status === "up" ? "bg-green-500" : system.status === "down" ? "bg-red-500" : "bg-yellow-500"
					)}
				/>
				<b className="font-medium text-foreground">{system.name}</b>
				{info?.t ? `· ${info.t} vCPU` : ""} · {count} containers
			</Link>
			<div className="ms-auto flex flex-wrap gap-5">
				<Gauge label="CPU" value={info?.cpu} />
				<Gauge label="Memória" value={info?.mp} />
				<Gauge label="Disco" value={info?.dp} />
			</div>
		</div>
	)
}

function Seg<T extends string>({
	value,
	options,
	onChange,
}: {
	value: T
	options: [T, string][]
	onChange: (v: T) => void
}) {
	return (
		<div className="inline-flex rounded-lg border bg-card p-0.5">
			{options.map(([k, label]) => (
				<button
					type="button"
					key={k}
					onClick={() => onChange(k)}
					className={cn(
						"rounded-md px-3 py-1.5 text-sm text-muted-foreground transition-colors",
						value === k && "bg-accent text-foreground"
					)}
				>
					{label}
				</button>
			))}
		</div>
	)
}

interface Tip {
	c: ContainerRecord
	x: number
	y: number
}

export default memo(function ContainersTreemap() {
	const data = useContainers()
	const systems = useStore($allSystemsById)
	const [metric, setMetric] = useState<Metric>("memory")
	const [grouping, setGrouping] = useState<Grouping>("project")
	const [query, setQuery] = useState("")
	const [tip, setTip] = useState<Tip | null>(null)
	const [sheetOpen, setSheetOpen] = useState(false)
	const active = useRef<ContainerRecord | null>(null)
	const [mapRef, size] = useSize<HTMLDivElement>()

	const systemList = useMemo(() => Object.values(systems).sort((a, b) => a.name.localeCompare(b.name)), [systems])
	const multiSystem = systemList.length > 1
	const q = query.trim().toLowerCase()

	const layout = useMemo(() => {
		const items = data ?? []
		const M = METRICS[metric]
		const PAD = 4
		const HEAD = 22
		const max = Math.max(0, ...items.map(M.value))
		const floor = max > 0 ? max * 0.004 : 1
		const val = (c: ContainerRecord) => Math.max(M.value(c), floor)
		const groupKey = (c: ContainerRecord) => {
			const g = getContainerGroup(c.name)
			return multiSystem ? `${systems[c.system]?.name ?? "?"} · ${g.label}` : g.label
		}
		const groups =
			grouping === "project"
				? Object.entries(
						items.reduce<Record<string, ContainerRecord[]>>((acc, c) => {
							const k = groupKey(c)
							if (!acc[k]) acc[k] = []
							acc[k].push(c)
							return acc
						}, {})
					).map(([id, cs]) => ({ item: { id, cs }, v: cs.reduce((s, c) => s + val(c), 0) }))
				: [{ item: { id: "_all", cs: items }, v: 1 }]
		const W = size.w
		const H = size.h
		const gRects =
			grouping === "project"
				? squarify(groups, PAD, PAD, W - 2 * PAD, H - 2 * PAD)
				: [{ item: groups[0].item, x: PAD, y: PAD, w: W - 2 * PAD, h: H - 2 * PAD }]
		return gRects.map((g) => {
			const showHead = grouping === "project" && g.h > 40 && g.w > 50
			const top = showHead ? HEAD : 0
			return {
				...g,
				showHead,
				sum: g.item.cs.reduce((s, c) => s + M.value(c), 0),
				tiles: squarify(
					g.item.cs.map((c) => ({ item: c, v: val(c) })),
					g.x + 2,
					g.y + top + 2,
					g.w - 4,
					g.h - top - 4
				),
			}
		})
	}, [data, metric, grouping, size.w, size.h, systems, multiSystem])

	const match = (c: ContainerRecord) =>
		!q ||
		`${c.name} ${c.image} ${getContainerGroup(c.name).label} ${systems[c.system]?.name ?? ""}`.toLowerCase().includes(q)
	const shown = (data ?? []).filter(match)

	return (
		<div className="flex min-h-0 flex-1 flex-col gap-3">
			{systemList.map((s) => (
				<SystemStrip key={s.id} system={s} count={(data ?? []).filter((c) => c.system === s.id).length} />
			))}
			<div className="flex flex-wrap items-center gap-3">
				<Seg
					value={metric}
					onChange={setMetric}
					options={[
						["memory", "Memória"],
						["cpu", "CPU"],
						["net", "Rede"],
					]}
				/>
				<Seg
					value={grouping}
					onChange={setGrouping}
					options={[
						["project", "Por projeto"],
						["none", "Sem grupo"],
					]}
				/>
				<Input
					className="w-56 bg-card"
					placeholder="Filtrar containers…"
					value={query}
					onChange={(e) => setQuery(e.target.value)}
				/>
				<span className="text-xs text-muted-foreground">
					{shown.length} de {data?.length ?? 0} containers · {fmtMem(shown.reduce((s, c) => s + c.memory, 0))} · CPU{" "}
					{fmtPct(shown.reduce((s, c) => s + c.cpu, 0))}
				</span>
				<div className="ms-auto flex items-center gap-2 text-xs text-muted-foreground">
					<span>
						Área = <b className="text-foreground">{METRICS[metric].area}</b> · Cor = intensidade
					</span>
					<div
						className="h-2 w-28 rounded"
						style={{ background: "linear-gradient(90deg,#16351f,#2f8f53,#c9922f,#d1453d)" }}
					/>
				</div>
			</div>
			<div ref={mapRef} className="relative min-h-0 flex-1 overflow-hidden rounded-lg border bg-card">
				{data === undefined && (
					<div className="absolute inset-0 grid place-items-center text-sm text-muted-foreground">
						Carregando containers…
					</div>
				)}
				{data?.length === 0 && (
					<div className="absolute inset-0 grid place-items-center text-sm text-muted-foreground">
						Nenhum container reportado.
					</div>
				)}
				{layout.map((g) => (
					<div
						key={g.item.id}
						className="absolute rounded-md transition-all duration-300"
						style={{ left: g.x, top: g.y, width: g.w, height: g.h }}
					>
						{g.showHead && (
							<button
								type="button"
								onClick={() => setQuery(g.item.id === "_all" ? "" : g.item.id)}
								className="absolute inset-x-0 top-0 flex h-[22px] gap-1.5 truncate px-2 pt-[3px] text-start text-[11px] font-semibold tracking-wide text-muted-foreground uppercase hover:text-foreground"
							>
								{g.item.id}
								<span className="font-normal normal-case">
									{g.item.cs.length} · {fmtMetric(metric, g.sum)}
								</span>
							</button>
						)}
					</div>
				))}
				{layout.flatMap((g) =>
					g.tiles.map((r) => {
						const c = r.item
						const xs = r.w < 46 || r.h < 30
						const big = r.w > 140 && r.h > 80
						const gap = 1.5
						return (
							<button
								type="button"
								key={c.id}
								onClick={() => {
									active.current = c
									setSheetOpen(true)
								}}
								onMouseMove={(e) => setTip({ c, x: e.clientX, y: e.clientY })}
								onMouseLeave={() => setTip(null)}
								className={cn(
									"absolute flex flex-col justify-between overflow-hidden rounded-[5px] text-start outline outline-black/35 transition-[left,top,width,height,filter] duration-300 hover:brightness-125",
									xs ? "p-0" : "px-2 py-1.5",
									!match(c) && "opacity-20"
								)}
								style={{
									left: r.x + gap,
									top: r.y + gap,
									width: Math.max(0, r.w - 2 * gap),
									height: Math.max(0, r.h - 2 * gap),
									background: heat(METRICS[metric].intensity(c)),
								}}
							>
								{!xs && (
									<>
										<span className="truncate text-xs font-semibold text-white">{c.name}</span>
										{big && (
											<span className="text-xl font-semibold tracking-tight text-white">
												{fmtMetric(metric, METRICS[metric].value(c))}
											</span>
										)}
										<span className="truncate text-[11px] text-white/80">
											{big ? c.image.split("/").pop() : fmtMetric(metric, METRICS[metric].value(c))}
										</span>
									</>
								)}
								{c.health === ContainerHealth.Healthy && (
									<i className="absolute top-1.5 right-1.5 size-[7px] rounded-full bg-green-400 shadow-[0_0_0_2px_rgba(0,0,0,.25)]" />
								)}
								{c.health === ContainerHealth.Unhealthy && (
									<i className="absolute top-1.5 right-1.5 size-[7px] rounded-full bg-red-500 shadow-[0_0_0_2px_rgba(0,0,0,.25)]" />
								)}
							</button>
						)
					})
				)}
			</div>
			{tip && (
				<div
					className="pointer-events-none fixed z-50 min-w-56 rounded-lg border bg-popover px-3 py-2.5 text-xs shadow-xl"
					style={{
						left: Math.min(tip.x + 14, window.innerWidth - 260),
						top: Math.min(tip.y + 14, window.innerHeight - 170),
					}}
				>
					<div className="mb-1.5 font-semibold">{tip.c.name}</div>
					{[
						["Projeto", getContainerGroup(tip.c.name).label],
						...(multiSystem ? [["Sistema", systems[tip.c.system]?.name ?? ""]] : []),
						["CPU", fmtPct(tip.c.cpu)],
						["Memória", fmtMem(tip.c.memory)],
						["Rede", fmtNet(tip.c.net)],
						["Status", tip.c.status],
					].map(([k, v]) => (
						<div key={k} className="flex justify-between gap-4 text-muted-foreground">
							{k} <b className="font-medium text-foreground">{v}</b>
						</div>
					))}
				</div>
			)}
			<ContainerSheet sheetOpen={sheetOpen} setSheetOpen={setSheetOpen} activeContainer={active} />
		</div>
	)
})
