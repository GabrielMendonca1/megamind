import { brandName } from "@/lib/branding"
import { BotIcon, LoaderCircleIcon, SparklesIcon, TerminalIcon, TriangleAlertIcon } from "lucide-react"
import type { ReactElement, ReactNode } from "react"
import { Card, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip"
import type { AgentRecord, ProjectStatus } from "@/lib/omni-api"
import { cn } from "@/lib/utils"

export const PROJECT_STATUS: ProjectStatus[] = ["active", "paused", "archived"]

export const PROJECT_LABEL: Record<ProjectStatus, string> = {
	active: "Ativo",
	paused: "Pausado",
	archived: "Arquivado",
}

/** Harnesses known today; an unknown one from a newer client falls back to its raw name. */
export const HARNESS_LABEL: Record<string, string> = {
	pi: "Pi",
	"claude-code": "Claude Code",
	codex: "Codex",
}

export const errorMessage = (error: unknown) => (error as Error)?.message ?? `O serviço ${brandName} não está disponível.`

/** `host/owner/name` → browsable https URL; empty for anything unexpected. */
export const repoUrl = (repoKey: string) => {
	const parts = repoKey.split("/")
	return parts.length === 3 && parts.every(Boolean) ? `https://${parts.join("/")}` : ""
}

/** `github.com/owner/name` → `owner/name`, which is what people recognise. */
export const shortRepo = (repoKey: string) => {
	const parts = repoKey.split("/")
	return parts.length === 3 ? `${parts[1]}/${parts[2]}` : repoKey
}

export const formatDate = (value: string | null | undefined) => {
	if (!value) return "—"
	const date = new Date(value)
	return Number.isNaN(date.getTime()) ? value : date.toLocaleString("pt-BR", { dateStyle: "short", timeStyle: "short" })
}

/** Short PT-BR relative time; "nunca" when the timestamp is missing. */
export const relativeTime = (value: string | null | undefined) => {
	if (!value) return "nunca"
	const time = new Date(value).getTime()
	if (Number.isNaN(time)) return value
	const seconds = Math.max(0, Math.round((Date.now() - time) / 1000))
	if (seconds < 60) return `há ${seconds} s`
	if (seconds < 3600) return `há ${Math.floor(seconds / 60)} min`
	if (seconds < 86_400) return `há ${Math.floor(seconds / 3600)} h`
	return `há ${Math.floor(seconds / 86_400)} d`
}

const HARNESS_ICON: Record<string, typeof BotIcon> = {
	pi: SparklesIcon,
	"claude-code": BotIcon,
	codex: TerminalIcon,
}

export function HarnessIcon({ harness, className }: { harness: AgentRecord["harness"]; className?: string }) {
	const Icon = HARNESS_ICON[harness] ?? BotIcon
	return <Icon className={cn("size-3.5 shrink-0", className)} aria-hidden="true" />
}

export function HarnessBadge({ harness }: { harness: AgentRecord["harness"] }) {
	return (
		<span className="inline-flex items-center gap-1 rounded-full border px-2 py-0.5 text-[11px] font-medium">
			<HarnessIcon harness={harness} />
			{HARNESS_LABEL[harness] ?? harness}
		</span>
	)
}

export function AgentStatusDot({ status, className }: { status: AgentRecord["status"]; className?: string }) {
	const active = status === "active"
	return (
		<span
			role="img"
			aria-label={active ? "Agente ativo" : "Agente visto recentemente"}
			className={cn(
				"size-2 shrink-0 rounded-full",
				active ? "bg-green-500 dark:bg-green-400" : "bg-amber-500 dark:bg-amber-400",
				className
			)}
		/>
	)
}

/** Wraps a disabled control so the reason is still discoverable. */
export function WriteGuard({
	disabled,
	reason,
	children,
}: {
	disabled: boolean
	reason: string
	children: ReactElement
}) {
	if (!disabled) return children
	return (
		<Tooltip>
			<TooltipTrigger asChild>
				<span className="inline-flex cursor-not-allowed" title={reason}>
					{children}
				</span>
			</TooltipTrigger>
			<TooltipContent>{reason}</TooltipContent>
		</Tooltip>
	)
}

export function ErrorCard({ title, detail }: { title: string; detail: string }) {
	return (
		<Card className="border-destructive/40">
			<CardHeader className="flex-row items-center gap-3 space-y-0">
				<TriangleAlertIcon className="size-5 shrink-0 text-destructive" />
				<div className="min-w-0">
					<CardTitle className="text-base">{title}</CardTitle>
					<CardDescription className="break-words mt-1">{detail}</CardDescription>
				</div>
			</CardHeader>
		</Card>
	)
}

export function ErrorNotice({ text }: { text: string }) {
	return (
		<div className="flex gap-2 rounded-md border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive">
			<TriangleAlertIcon className="size-4 shrink-0 mt-0.5" />
			<span className="break-words">{text}</span>
		</div>
	)
}

export function Loading({ label }: { label: string }) {
	return (
		<div className="flex items-center justify-center gap-2 py-6 text-sm text-muted-foreground">
			<LoaderCircleIcon className="size-4 animate-spin" /> {label}
		</div>
	)
}

export function EmptyHint({ children }: { children: ReactNode }) {
	return <p className="py-4 text-center text-sm text-muted-foreground">{children}</p>
}

/** Status filter chips for the project list. */
export function StatusChips<S extends string>({
	statuses,
	labels,
	counts,
	value,
	onChange,
}: {
	statuses: readonly S[]
	labels: Record<S, string>
	/** Omitted renders the label alone. */
	counts?: Map<S, number>
	value: S[]
	onChange: (next: S[]) => void
}) {
	return (
		<>
			{statuses.map((status) => (
				<StatusChip
					key={status}
					label={counts ? `${labels[status]} ${counts.get(status) ?? 0}` : labels[status]}
					active={value.includes(status)}
					onToggle={() =>
						onChange(value.includes(status) ? value.filter((item) => item !== status) : [...value, status])
					}
				/>
			))}
		</>
	)
}

export function StatusChip({ label, active, onToggle }: { label: string; active: boolean; onToggle: () => void }) {
	return (
		<button
			type="button"
			aria-pressed={active}
			onClick={onToggle}
			className={cn(
				"rounded-full border px-2 py-0.5 text-[11px] transition-colors hover:bg-muted",
				active && "border-primary/60 bg-primary/10"
			)}
		>
			{label}
		</button>
	)
}
