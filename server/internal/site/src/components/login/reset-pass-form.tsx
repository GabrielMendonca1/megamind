import { getPagePath } from "@nanostores/router"
import { LoaderCircle, LockIcon } from "lucide-react"
import { useCallback, useState } from "react"
import { pb } from "@/lib/api"
import { cn } from "@/lib/utils"
import { $router, navigate } from "../router"
import { buttonVariants } from "../ui/button"
import { Input } from "../ui/input"
import { Label } from "../ui/label"
import { toast } from "../ui/use-toast"

export default function ResetPassword({ token }: { token: string }) {
	const [isLoading, setIsLoading] = useState(false)
	const [password, setPassword] = useState("")
	const [passwordConfirm, setPasswordConfirm] = useState("")

	const handleSubmit = useCallback(
		async (e: React.FormEvent<HTMLFormElement>) => {
			e.preventDefault()
			if (password.length < 8) {
				toast({ title: "Senha muito curta", description: "Use pelo menos 8 caracteres.", variant: "destructive" })
				return
			}
			if (password !== passwordConfirm) {
				toast({ title: "As senhas não conferem", variant: "destructive" })
				return
			}
			setIsLoading(true)
			try {
				await pb.collection("users").confirmPasswordReset(token, password, passwordConfirm)
				toast({ title: "Senha redefinida", description: "Entre com a nova senha." })
				navigate(getPagePath($router, "home"))
			} catch {
				toast({
					title: "Não foi possível redefinir a senha",
					description: "O link pode ter expirado. Peça um novo.",
					variant: "destructive",
				})
			} finally {
				setIsLoading(false)
			}
		},
		[token, password, passwordConfirm]
	)

	return (
		<form onSubmit={handleSubmit}>
			<div className="grid gap-3">
				<div className="grid gap-1 relative">
					<LockIcon className="absolute left-3 top-3 h-4 w-4 text-muted-foreground" />
					<Label className="sr-only" htmlFor="password">
						Nova senha
					</Label>
					<Input
						value={password}
						onChange={(e) => setPassword(e.target.value)}
						id="password"
						name="password"
						type="password"
						placeholder="Nova senha"
						autoComplete="new-password"
						required
						disabled={isLoading}
						className="ps-9"
					/>
				</div>
				<div className="grid gap-1 relative">
					<LockIcon className="absolute left-3 top-3 h-4 w-4 text-muted-foreground" />
					<Label className="sr-only" htmlFor="passwordConfirm">
						Confirmar senha
					</Label>
					<Input
						value={passwordConfirm}
						onChange={(e) => setPasswordConfirm(e.target.value)}
						id="passwordConfirm"
						name="passwordConfirm"
						type="password"
						placeholder="Confirmar senha"
						autoComplete="new-password"
						required
						disabled={isLoading}
						className="ps-9"
					/>
				</div>
				<button className={cn(buttonVariants())} disabled={isLoading}>
					{isLoading ? <LoaderCircle className="me-2 h-4 w-4 animate-spin" /> : <LockIcon className="me-2 h-4 w-4" />}
					Redefinir senha
				</button>
			</div>
		</form>
	)
}
