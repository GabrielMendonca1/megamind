import { brandName } from "@/lib/branding"
import {
	CheckCircle2Icon,
	ChevronDownIcon,
	KeyRoundIcon,
	LoaderCircleIcon,
	RefreshCwIcon,
	ShieldCheckIcon,
	ShieldXIcon,
} from "lucide-react"
import { useCallback, useEffect, useState } from "react"
import {
	AgentStatusDot,
	ErrorNotice,
	errorMessage,
	formatDate,
	HarnessBadge,
	relativeTime,
} from "@/components/omni/common"
import {
	AlertDialog,
	AlertDialogAction,
	AlertDialogCancel,
	AlertDialogContent,
	AlertDialogDescription,
	AlertDialogFooter,
	AlertDialogHeader,
	AlertDialogTitle,
	AlertDialogTrigger,
} from "@/components/ui/alert-dialog"
import { Badge } from "@/components/ui/badge"
import { Button, buttonVariants } from "@/components/ui/button"
import { Card, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card"
import { Collapsible } from "@/components/ui/collapsible"
import { InputOTP, InputOTPGroup, InputOTPSeparator, InputOTPSlot } from "@/components/ui/otp"
import { Label } from "@/components/ui/label"
import { pb } from "@/lib/api"
import { omniApi, type AgentRecord, type DeviceRecord, type EnrollmentInspection } from "@/lib/omni-api"
import { cn } from "@/lib/utils"

/** Crockford base32 alphabet accepted by the enrollment endpoints (no I, L, O, U). */
const CODE_ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"
const CODE_LENGTH = 12

/** Uppercases, folds the ambiguous letters onto their digits and drops anything outside the alphabet. */
const normalizeCode = (value: string) =>
	Array.from(value.toUpperCase().replace(/[IL]/g, "1").replace(/O/g, "0"))
		.filter((char) => CODE_ALPHABET.includes(char))
		.join("")

const isCompleteCode = (value: string) => value.length === CODE_LENGTH && normalizeCode(value) === value

const statusLabel: Record<DeviceRecord["status"], string> = {
	active: "Ativo",
	revoked: "Revogado",
	expired: "Expirado",
}

export default function Devices({ approval = false }: { approval?: boolean }) {
	useEffect(() => {
		document.title = approval ? `Autorizar dispositivo | ${brandName}` : `Dispositivos | ${brandName}`
	}, [approval])
	return approval ? <Approval /> : <DeviceList />
}

function DeviceList() {
	const [devices, setDevices] = useState<DeviceRecord[] | null>(null)
	const [agents, setAgents] = useState<AgentRecord[]>([])
	const [agentsUnavailable, setAgentsUnavailable] = useState(false)
	const [error, setError] = useState<string | null>(null)
	const [revoking, setRevoking] = useState<string | null>(null)

	const load = useCallback(async () => {
		const [deviceResult, agentResult] = await Promise.allSettled([omniApi.listDevices(), omniApi.listAgents()])
		if (deviceResult.status === "fulfilled") {
			setDevices(deviceResult.value.items)
			setError(null)
		} else {
			setError(errorMessage(deviceResult.reason))
			setDevices([])
		}
		setAgents(agentResult.status === "fulfilled" ? agentResult.value : [])
		setAgentsUnavailable(agentResult.status === "rejected")
	}, [])

	useEffect(() => {
		load()
	}, [load])

	const revoke = async (device: DeviceRecord) => {
		setRevoking(device.id)
		setError(null)
		try {
			await omniApi.revokeDevice(device.id)
			await load()
		} catch (cause) {
			setError(errorMessage(cause))
		} finally {
			setRevoking(null)
		}
	}

	const active = (devices ?? []).filter((device) => device.status === "active")
	const inactive = (devices ?? []).filter((device) => device.status !== "active")
	const agentFor = (deviceId: string) => agents.filter((agent) => agent.device_id === deviceId)

	const renderCard = (device: DeviceRecord) => {
		const deviceAgents = agentFor(device.id)
		return (
			<Card key={device.id}>
				<CardHeader className="pb-3">
					<div className="flex items-start gap-2">
						<CardTitle className="text-base break-words me-auto">{device.label}</CardTitle>
						<Badge variant={device.status === "active" ? "secondary" : "outline"}>{statusLabel[device.status]}</Badge>
					</div>
					<CardDescription className="break-all">Proprietário: {device.owner_id}</CardDescription>
				</CardHeader>
				<CardContent className="grid gap-3 text-sm">
					<dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-1 text-muted-foreground">
						<dt>Criado</dt>
						<dd>{formatDate(device.created_at)}</dd>
						<dt>Expira</dt>
						<dd>{formatDate(device.expires_at)}</dd>
						<dt>Último uso</dt>
						<dd>{relativeTime(device.last_used_at)}</dd>
						{device.revoked_at && (
							<>
								<dt>Revogado</dt>
								<dd>{formatDate(device.revoked_at)}</dd>
							</>
						)}
					</dl>
					{deviceAgents.length > 0 && (
						<div className="grid gap-1.5 rounded-md border p-2">
							{deviceAgents.map((agent) => (
								<div key={agent.session_id} className="flex items-center gap-2 text-xs">
									<AgentStatusDot status={agent.status} />
									<span className="truncate me-auto">{agent.label}</span>
									<HarnessBadge harness={agent.harness} />
								</div>
							))}
						</div>
					)}
					{device.status === "active" && (
						<AlertDialog>
							<AlertDialogTrigger asChild>
								<Button
									variant="outline"
									className="text-destructive hover:text-destructive"
									disabled={revoking === device.id}
								>
									{revoking === device.id ? (
										<LoaderCircleIcon className="size-4 me-2 animate-spin" />
									) : (
										<ShieldXIcon className="size-4 me-2" />
									)}
									Revogar
								</Button>
							</AlertDialogTrigger>
							<AlertDialogContent>
								<AlertDialogHeader>
									<AlertDialogTitle>Revogar “{device.label}”?</AlertDialogTitle>
									<AlertDialogDescription>
										O acesso deste computador será bloqueado imediatamente. É preciso um novo cadastro para reativá-lo.
									</AlertDialogDescription>
								</AlertDialogHeader>
								<AlertDialogFooter>
									<AlertDialogCancel>Cancelar</AlertDialogCancel>
									<AlertDialogAction
										className={cn(buttonVariants({ variant: "destructive" }))}
										onClick={() => revoke(device)}
									>
										Revogar
									</AlertDialogAction>
								</AlertDialogFooter>
							</AlertDialogContent>
						</AlertDialog>
					)}
				</CardContent>
			</Card>
		)
	}

	return (
		<div className="grid gap-5 pb-8">
			<div className="flex flex-wrap items-end gap-3">
				<div className="me-auto">
					<h1 className="text-2xl font-semibold mb-1">Dispositivos</h1>
					<p className="text-sm text-muted-foreground">Computadores autorizados a acessar os Projetos do {brandName}.</p>
				</div>
				<Button variant="outline" size="sm" onClick={load}>
					<RefreshCwIcon className="size-4 me-2" /> Atualizar
				</Button>
			</div>

			{devices !== null && <ConnectSection defaultOpen={active.length === 0} />}
			{error && <ErrorNotice text={error} />}
			{agentsUnavailable && (
				<p className="text-xs text-muted-foreground">Presença de agentes indisponível no momento.</p>
			)}

			{devices === null ? (
				<Loading />
			) : devices.length === 0 && !error ? (
				<Card>
					<CardHeader className="items-center text-center py-12">
						<KeyRoundIcon className="size-8 text-muted-foreground mb-2" />
						<CardTitle>Nenhum dispositivo autorizado</CardTitle>
						<CardDescription>
							Inicie o cadastro pelo Prometheus no computador que deseja autorizar.
						</CardDescription>
					</CardHeader>
				</Card>
			) : (
				<div className="grid gap-5">
					<Collapsible title={`Ativos (${active.length})`} defaultOpen icon={<ShieldCheckIcon className="size-4" />}>
						{active.length === 0 ? (
							<p className="text-sm text-muted-foreground">Nenhum dispositivo ativo.</p>
						) : (
							<div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3">{active.map(renderCard)}</div>
						)}
					</Collapsible>
					{inactive.length > 0 && (
						<Collapsible
							title={`Revogados ou expirados (${inactive.length})`}
							icon={<ShieldXIcon className="size-4" />}
						>
							<div className="grid gap-3 md:grid-cols-2 xl:grid-cols-3">{inactive.map(renderCard)}</div>
						</Collapsible>
					)}
				</div>
			)}
		</div>
	)
}

/** "Conectar este computador" stays available, open by default when no device is active. */
function ConnectSection({ defaultOpen }: { defaultOpen: boolean }) {
	const [open, setOpen] = useState(defaultOpen)
	return (
		<div className="grid gap-3">
			<Button
				variant="outline"
				className="justify-between"
				aria-expanded={open}
				aria-controls="omni-connect-panel"
				onClick={() => setOpen((current) => !current)}
			>
				<span>Conectar este computador</span>
				<ChevronDownIcon className={cn("size-4 transition-transform", open && "rotate-180")} />
			</Button>
			{open && (
				<div id="omni-connect-panel" className="text-sm text-muted-foreground grid gap-2">
					<p>
						Instale o Prometheus neste computador e, no menu {brandName}, escolha conectar. O app abre o código de matrícula
						para você conferir e aprovar nesta página.
					</p>
					<p>Você pode revogar o acesso deste computador aqui a qualquer momento.</p>
				</div>
			)}
		</div>
	)
}

const STEPS = ["Código", "Conferir", "Resultado"] as const

function Stepper({ current }: { current: 0 | 1 | 2 }) {
	return (
		<ol className="flex items-center gap-2 text-sm" aria-label="Etapas da autorização">
			{STEPS.map((label, index) => (
				<li key={label} className="flex items-center gap-2">
					<span
						aria-current={index === current ? "step" : undefined}
						className={cn(
							"flex items-center gap-2 rounded-full border px-3 py-1",
							index === current && "border-primary/60 bg-primary/10 font-medium",
							index < current && "text-muted-foreground"
						)}
					>
						<span className="flex size-5 items-center justify-center rounded-full border text-xs">{index + 1}</span>
						{label}
					</span>
					{index < STEPS.length - 1 && <span className="h-px w-4 bg-border" aria-hidden="true" />}
				</li>
			))}
		</ol>
	)
}

function Approval() {
	const [code, setCode] = useState("")
	const [inspection, setInspection] = useState<EnrollmentInspection | null>(null)
	const [busy, setBusy] = useState(false)
	const [error, setError] = useState<string | null>(null)
	const [complete, setComplete] = useState<"approved" | "denied" | null>(null)
	const step: 0 | 1 | 2 = complete ? 2 : inspection ? 1 : 0

	const inspect = async () => {
		if (!isCompleteCode(code)) return setError("Digite o código de 12 caracteres exibido no computador.")
		setBusy(true)
		setError(null)
		try {
			setInspection(await omniApi.inspectEnrollment(code))
		} catch (cause) {
			setError(errorMessage(cause))
			setInspection(null)
		} finally {
			setBusy(false)
		}
	}

	const decide = async (decision: "approved" | "denied") => {
		setBusy(true)
		setError(null)
		try {
			if (decision === "approved") await omniApi.approveEnrollment(code)
			else await omniApi.denyEnrollment(code)
			setComplete(decision)
			setInspection(null)
		} catch (cause) {
			setError(errorMessage(cause))
		} finally {
			setBusy(false)
		}
	}

	const restart = () => {
		setComplete(null)
		setInspection(null)
		setCode("")
		setError(null)
	}

	return (
		<div className="max-w-xl mx-auto grid gap-5 pb-8">
			<div>
				<h1 className="text-2xl font-semibold mb-1">Autorizar dispositivo</h1>
				<p className="text-sm text-muted-foreground">Digite somente o código exibido pelo instalador no computador.</p>
			</div>
			<Stepper current={step} />

			{step === 0 && (
				<Card>
					<CardHeader>
						<CardTitle className="text-base">Código de autorização</CardTitle>
						<CardDescription>Nunca cole uma credencial ou token nesta página.</CardDescription>
					</CardHeader>
					<CardContent className="grid gap-4">
						<div className="grid gap-2">
							<Label htmlFor="device-code">Código de 12 caracteres</Label>
							<InputOTP
								id="device-code"
								maxLength={CODE_LENGTH}
								aria-describedby="device-code-hint"
								value={code}
								autoFocus
								pattern="^[0-9a-zA-Z]+$"
								containerClassName="flex-wrap"
								onChange={(value) => setCode(normalizeCode(value))}
								onComplete={inspect}
							>
								<InputOTPGroup>
									{[0, 1, 2, 3].map((index) => (
										<InputOTPSlot key={index} index={index} className="font-mono uppercase" />
									))}
								</InputOTPGroup>
								<InputOTPSeparator />
								<InputOTPGroup>
									{[4, 5, 6, 7].map((index) => (
										<InputOTPSlot key={index} index={index} className="font-mono uppercase" />
									))}
								</InputOTPGroup>
								<InputOTPSeparator />
								<InputOTPGroup>
									{[8, 9, 10, 11].map((index) => (
										<InputOTPSlot key={index} index={index} className="font-mono uppercase" />
									))}
								</InputOTPGroup>
							</InputOTP>
							<p id="device-code-hint" className="text-xs text-muted-foreground">
								Números e letras, sem I, L, O, U.
							</p>
						</div>
						{error && <ErrorNotice text={error} />}
						<Button disabled={busy || !isCompleteCode(code)} onClick={inspect}>
							{busy && <LoaderCircleIcon className="size-4 me-2 animate-spin" />} Conferir solicitação
						</Button>
					</CardContent>
				</Card>
			)}

			{step === 1 && inspection && (
				<Card>
					<CardHeader>
						<CardTitle className="text-base">Conferir solicitação</CardTitle>
						<CardDescription>Autorize apenas se reconhecer este computador.</CardDescription>
					</CardHeader>
					<CardContent className="grid gap-4">
						<dl className="grid gap-3 rounded-md border bg-muted/20 p-4">
							<div>
								<dt className="text-sm text-muted-foreground">Computador</dt>
								<dd className="text-lg font-semibold break-words">{inspection.label}</dd>
							</div>
							<div>
								<dt className="text-sm text-muted-foreground">Conta que autorizará</dt>
								<dd className="font-medium break-all">{pb.authStore.record?.email ?? pb.authStore.record?.id}</dd>
							</div>
							<div>
								<dt className="text-sm text-muted-foreground">Solicitação expira em</dt>
								<dd className="font-medium">
									{formatDate(inspection.expires_at)}{" "}
									<span className="text-xs text-muted-foreground">({relativeTime(inspection.expires_at)})</span>
								</dd>
							</div>
						</dl>
						{error && <ErrorNotice text={error} />}
						{inspection.status === "pending" ? (
							<div className="grid gap-2 sm:grid-cols-2">
								<AlertDialog>
									<AlertDialogTrigger asChild>
										<Button variant="destructive" disabled={busy}>
											Negar
										</Button>
									</AlertDialogTrigger>
									<AlertDialogContent>
										<AlertDialogHeader>
											<AlertDialogTitle>Negar esta solicitação?</AlertDialogTitle>
											<AlertDialogDescription>
												O computador “{inspection.label}” não receberá acesso e o código será invalidado.
											</AlertDialogDescription>
										</AlertDialogHeader>
										<AlertDialogFooter>
											<AlertDialogCancel>Cancelar</AlertDialogCancel>
											<AlertDialogAction
												className={cn(buttonVariants({ variant: "destructive" }))}
												onClick={() => decide("denied")}
											>
												Negar acesso
											</AlertDialogAction>
										</AlertDialogFooter>
									</AlertDialogContent>
								</AlertDialog>
								<Button disabled={busy} onClick={() => decide("approved")}>
									{busy && <LoaderCircleIcon className="size-4 me-2 animate-spin" />} Autorizar
								</Button>
							</div>
						) : (
							<p className="text-sm text-muted-foreground">
								Esta solicitação não está mais pendente (estado: {inspection.status}).
							</p>
						)}
						<Button variant="ghost" disabled={busy} onClick={restart}>
							Usar outro código
						</Button>
					</CardContent>
				</Card>
			)}

			{step === 2 && complete && (
				<Card>
					<CardHeader className="items-center text-center py-10">
						{complete === "approved" ? (
							<CheckCircle2Icon className="size-9 text-green-600 mb-2" />
						) : (
							<ShieldXIcon className="size-9 text-muted-foreground mb-2" />
						)}
						<CardTitle>{complete === "approved" ? "Dispositivo autorizado" : "Solicitação negada"}</CardTitle>
						<CardDescription>
							{complete === "approved"
								? "Volte ao terminal: o instalador conclui a configuração sozinho. Nenhuma credencial foi enviada a este navegador."
								: "Volte ao terminal: o computador não receberá acesso e o instalador pode ser interrompido."}
						</CardDescription>
					</CardHeader>
					<CardContent className="flex flex-wrap justify-center gap-2">
						<Button variant="outline" onClick={restart}>
							Autorizar outro computador
						</Button>
					</CardContent>
				</Card>
			)}
		</div>
	)
}

function Loading() {
	return (
		<div className="flex items-center justify-center gap-2 py-12 text-sm text-muted-foreground">
			<LoaderCircleIcon className="size-4 animate-spin" /> Carregando dispositivos…
		</div>
	)
}
