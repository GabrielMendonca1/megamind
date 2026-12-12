import { REGEXP_ONLY_DIGITS } from "input-otp"
import { ArrowLeftIcon, LoaderCircle, MailIcon, SendHorizonalIcon } from "lucide-react"
import { useCallback, useEffect, useId, useRef, useState } from "react"
import { InputOTP, InputOTPGroup, InputOTPSlot } from "@/components/ui/otp"
import { pb } from "@/lib/api"
import { $authenticated } from "@/lib/stores"
import { cn } from "@/lib/utils"
import { buttonVariants } from "../ui/button"
import { Input } from "../ui/input"
import { Label } from "../ui/label"

/** Fluxo opt-in de login por código de e-mail (EMAIL_CODE_LOGIN no hub). */

const RESEND_COOLDOWN_SECONDS = 60
const CODE_LENGTH = 6
const SEND_ERROR = "Não foi possível enviar o código agora. Tente novamente em instantes."
const CODE_ERROR = "Código inválido ou expirado. Peça um novo código."

type Operation = "send" | "verify" | undefined

export function EmailCodeLoginForm() {
	const [email, setEmail] = useState("")
	const [otpId, setOtpId] = useState<string | undefined>()
	const [code, setCode] = useState("")
	const [operation, setOperation] = useState<Operation>()
	const [error, setError] = useState<string | undefined>()
	const [cooldown, setCooldown] = useState(0)
	const operationRef = useRef<Operation>(undefined)
	const mountedRef = useRef(true)
	const requestId = useId()
	const sendRequestKey = `omni-email-code-send-${requestId}`
	const verifyRequestKey = `omni-email-code-verify-${requestId}`
	const errorId = `${requestId}-error`

	useEffect(() => {
		mountedRef.current = true
		return () => {
			mountedRef.current = false
			pb.cancelRequest(sendRequestKey)
			pb.cancelRequest(verifyRequestKey)
		}
	}, [sendRequestKey, verifyRequestKey])

	useEffect(() => {
		if (cooldown <= 0) {
			return
		}
		const timer = setTimeout(() => setCooldown((seconds) => seconds - 1), 1000)
		return () => clearTimeout(timer)
	}, [cooldown])

	const finishOperation = useCallback(() => {
		operationRef.current = undefined
		if (mountedRef.current) {
			setOperation(undefined)
		}
	}, [])

	const requestCode = useCallback(
		async (address: string) => {
			const normalizedAddress = address.trim()
			// The ref closes the same-render gap before React applies disabled states.
			if (operationRef.current || !normalizedAddress) {
				return
			}
			operationRef.current = "send"
			setOperation("send")
			setError(undefined)
			setEmail(normalizedAddress)
			try {
				const response = await pb.collection("users").requestOTP(normalizedAddress, { requestKey: sendRequestKey })
				if (!mountedRef.current) {
					return
				}
				setOtpId(response.otpId)
				setCode("")
				setCooldown(RESEND_COOLDOWN_SECONDS)
			} catch {
				if (mountedRef.current) {
					setError(SEND_ERROR)
				}
			} finally {
				finishOperation()
			}
		},
		[finishOperation, sendRequestKey]
	)

	const verifyCode = useCallback(
		async (submittedCode: string) => {
			const currentOtpId = otpId
			if (operationRef.current || !currentOtpId || submittedCode.length !== CODE_LENGTH) {
				return
			}
			operationRef.current = "verify"
			setOperation("verify")
			setError(undefined)
			try {
				await pb.collection("users").authWithOTP(currentOtpId, submittedCode, { requestKey: verifyRequestKey })
				if (mountedRef.current && operationRef.current === "verify" && otpId === currentOtpId) {
					$authenticated.set(true)
				}
			} catch {
				if (mountedRef.current) {
					setError(CODE_ERROR)
					setCode("")
				}
			} finally {
				finishOperation()
			}
		},
		[finishOperation, otpId, verifyRequestKey]
	)

	const busy = operation !== undefined

	if (otpId) {
		return (
			<form
				className="grid gap-3 justify-items-center"
				onSubmit={(event) => {
					event.preventDefault()
					verifyCode(code)
				}}
			>
				<InputOTP
					maxLength={CODE_LENGTH}
					pattern={REGEXP_ONLY_DIGITS}
					inputMode="numeric"
					value={code}
					onChange={(value) => {
						setCode(value)
						setError(undefined)
					}}
					onComplete={verifyCode}
					disabled={busy}
					autoFocus
					aria-label="Código de acesso"
					aria-invalid={Boolean(error)}
					aria-describedby={error ? errorId : undefined}
				>
					<InputOTPGroup>
						{Array.from({ length: CODE_LENGTH }).map((_, index) => (
							<InputOTPSlot key={index} index={index} />
						))}
					</InputOTPGroup>
				</InputOTP>
				<p className="text-center text-sm text-muted-foreground">
					Se houver uma conta para <span className="text-foreground">{email}</span>, o código chega em instantes. Ele
					vale por 10 minutos.
				</p>
				{error && (
					<p id={errorId} role="alert" aria-live="polite" className="px-1 text-xs text-red-600 text-center">
						{error}
					</p>
				)}
				{operation === "verify" && <LoaderCircle className="h-4 w-4 animate-spin text-muted-foreground" />}
				<button type="submit" className="sr-only" disabled={busy || code.length !== CODE_LENGTH}>
					Verificar código
				</button>
				<div className="grid gap-1 justify-items-center">
					<button
						type="button"
						onClick={() => requestCode(email)}
						disabled={cooldown > 0 || busy}
						className={cn(buttonVariants({ variant: "link" }), "h-auto p-0 text-sm")}
					>
						{cooldown > 0 ? `Reenviar código em ${cooldown}s` : "Reenviar código"}
					</button>
					<button
						type="button"
						onClick={() => {
							if (operationRef.current) return
							setOtpId(undefined)
							setCode("")
							setError(undefined)
							setCooldown(0)
						}}
						disabled={busy}
						className={cn(buttonVariants({ variant: "link" }), "h-auto p-0 text-sm text-muted-foreground")}
					>
						<ArrowLeftIcon className="me-1 h-3 w-3" />
						Usar outro e-mail
					</button>
				</div>
			</form>
		)
	}

	return (
		<form
			onSubmit={(event) => {
				event.preventDefault()
				requestCode(email)
			}}
		>
			<div className="grid gap-3">
				<div className="grid gap-1 relative">
					<MailIcon className="absolute left-3 top-3 h-4 w-4 text-muted-foreground" />
					<Label className="sr-only" htmlFor="email">
						E-mail
					</Label>
					<Input
						value={email}
						onChange={(event) => {
							if (operationRef.current) return
							setEmail(event.target.value)
							setError(undefined)
						}}
						id="email"
						name="email"
						required
						placeholder="seu@email.com"
						type="email"
						autoCapitalize="none"
						autoComplete="email"
						autoCorrect="off"
						disabled={busy}
						aria-invalid={Boolean(error)}
						aria-describedby={error ? errorId : undefined}
						className="ps-9"
					/>
				</div>
				{error && (
					<p id={errorId} role="alert" aria-live="polite" className="px-1 text-xs text-red-600">
						{error}
					</p>
				)}
				<button className={cn(buttonVariants())} disabled={busy}>
					{operation === "send" ? (
						<LoaderCircle className="me-2 h-4 w-4 animate-spin" />
					) : (
						<SendHorizonalIcon className="me-2 h-4 w-4" />
					)}
					Enviar código
				</button>
				<p className="text-center text-xs text-muted-foreground">
					Enviaremos um código de {CODE_LENGTH} dígitos para o seu e-mail. O acesso é só para contas já cadastradas no
					Mainframe.
				</p>
			</div>
		</form>
	)
}
