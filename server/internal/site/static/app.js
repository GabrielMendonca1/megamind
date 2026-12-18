// Megamind hub pages: sign-in, password reset, devices, device approval.
// Plain browser JavaScript, no build step. The session is stored in
// localStorage["pocketbase_auth"] as {token, record}, shared with the OIDC
// completion page and the OAuth consent page.
"use strict";

(() => {
	const body = document.body;
	const API = body.dataset.api || "/api/omni";
	const NAME = body.dataset.name || "Megamind";
	const AUTH_KEY = "pocketbase_auth";
	const NEXT_KEY = "megamind_next";
	const $ = (id) => document.getElementById(id);

	const UNAVAILABLE = `Não foi possível acessar o serviço ${NAME}.`;
	const errorLabels = {
		invalid_request: "A solicitação é inválida.",
		unauthenticated: "Sua sessão não está autenticada.",
		forbidden: "Você não tem permissão para esta ação.",
		not_found: "O registro não foi encontrado.",
		conflict: "O registro foi alterado por outra pessoa. Recarregue a versão atual.",
		rate_limited: "Muitas tentativas. Aguarde antes de tentar novamente.",
		upstream_failure: `O serviço ${NAME} retornou uma resposta inválida.`,
		upstream_unavailable: `O serviço ${NAME} não está disponível.`,
	};

	class ApiError extends Error {
		constructor(message, code, status) {
			super(message);
			this.code = code;
			this.status = status;
		}
	}

	// ---- session ----------------------------------------------------------

	function session() {
		try {
			const value = JSON.parse(localStorage.getItem(AUTH_KEY) || "null");
			return value && typeof value.token === "string" && value.token ? value : null;
		} catch {
			return null;
		}
	}

	function tokenFresh(token) {
		try {
			const payload = JSON.parse(atob(token.split(".")[1].replace(/-/g, "+").replace(/_/g, "/")));
			return !payload.exp || payload.exp * 1000 > Date.now() + 10000;
		} catch {
			return false;
		}
	}

	const saveSession = (data) => localStorage.setItem(AUTH_KEY, JSON.stringify({ token: data.token, record: data.record }));
	const clearSession = () => localStorage.removeItem(AUTH_KEY);

	// Only same-origin paths: "/x" but not "//host" or "/\host".
	const safeNext = (value) => (typeof value === "string" && /^\/(?![/\\])/.test(value) ? value : "");

	function toSignIn() {
		clearSession();
		location.replace("/?next=" + encodeURIComponent(location.pathname + location.search));
	}

	function requireSession() {
		const current = session();
		if (!current || !tokenFresh(current.token)) {
			toSignIn();
			return null;
		}
		return current;
	}

	function afterSignIn() {
		const next = safeNext(new URLSearchParams(location.search).get("next")) || safeNext(sessionStorage.getItem(NEXT_KEY));
		sessionStorage.removeItem(NEXT_KEY);
		location.replace(next || "/devices");
	}

	// ---- http -------------------------------------------------------------

	async function call(method, path, payload, authed = false) {
		const headers = { Accept: "application/json" };
		if (payload !== undefined) headers["Content-Type"] = "application/json";
		const current = authed ? session() : null;
		if (current) headers.Authorization = current.token;
		let response;
		try {
			response = await fetch(path, {
				method,
				headers,
				body: payload === undefined ? undefined : JSON.stringify(payload),
				credentials: "same-origin",
				cache: "no-store",
			});
		} catch {
			throw new ApiError(UNAVAILABLE, "network", 0);
		}
		let data = null;
		const text = await response.text();
		if (text) {
			try {
				data = JSON.parse(text);
			} catch {
				data = null;
			}
		}
		if (!response.ok) {
			// Megamind routes answer {error: {code, message}}; PocketBase answers {status, message}.
			const detail = data && data.error && typeof data.error === "object" ? data.error : {};
			const code =
				detail.code ||
				(response.status === 401 ? "unauthenticated" : response.status === 429 ? "rate_limited" : "request_failed");
			throw new ApiError(errorLabels[code] || detail.message || (data && data.message) || UNAVAILABLE, code, response.status);
		}
		return data;
	}

	// A 401 on a signed-in page means the session is gone: sign in again.
	function failure(error) {
		if (error instanceof ApiError && error.status === 401) {
			toSignIn();
			return "";
		}
		return (error && error.message) || UNAVAILABLE;
	}

	// Extends the session and refreshes the stored record, like the old web app.
	function refreshSession() {
		call("POST", "/api/collections/users/auth-refresh", undefined, true)
			.then((data) => {
				if (data && data.token) {
					saveSession(data);
					showAccount();
				}
			})
			.catch((error) => {
				if (error instanceof ApiError && error.status === 401) toSignIn();
			});
	}

	// ---- ui helpers -------------------------------------------------------

	function setStatus(text, kind) {
		const status = $("status");
		if (!status) return;
		status.textContent = text || "";
		status.className = "status" + (text && kind ? " " + kind : "");
	}

	function el(tag, props, ...children) {
		const node = document.createElement(tag);
		for (const [key, value] of Object.entries(props || {})) {
			if (value === undefined || value === null || value === false) continue;
			if (key === "className") node.className = value;
			else if (key === "text") node.textContent = value;
			else if (key.startsWith("on")) node.addEventListener(key.slice(2), value);
			else node.setAttribute(key, value === true ? "" : value);
		}
		for (const child of children) {
			if (child === null || child === undefined || child === false) continue;
			node.append(child instanceof Node ? child : String(child));
		}
		return node;
	}

	// Disables the button (all buttons of its form, or every button given) while task runs.
	async function busy(button, task) {
		const buttons = Array.isArray(button)
			? button
			: button && button.form
				? Array.from(button.form.querySelectorAll("button"))
				: [button];
		for (const item of buttons) if (item) item.disabled = true;
		try {
			return await task();
		} finally {
			for (const item of buttons) if (item) item.disabled = false;
		}
	}

	// <dialog> confirmation; resolves true only on the confirm button.
	function confirmAction(title, text, okLabel) {
		const dialog = $("confirm");
		if (!dialog || typeof dialog.showModal !== "function") return Promise.resolve(window.confirm(title + "\n\n" + text));
		$("confirm-title").textContent = title;
		$("confirm-text").textContent = text;
		$("confirm-ok").textContent = okLabel;
		return new Promise((resolve) => {
			const done = (value) => {
				$("confirm-ok").removeEventListener("click", ok);
				$("confirm-cancel").removeEventListener("click", cancel);
				dialog.removeEventListener("close", cancel);
				if (dialog.open) dialog.close();
				resolve(value);
			};
			const ok = () => done(true);
			const cancel = () => done(false);
			$("confirm-ok").addEventListener("click", ok);
			$("confirm-cancel").addEventListener("click", cancel);
			dialog.addEventListener("close", cancel);
			dialog.showModal();
			$("confirm-cancel").focus();
		});
	}

	// PocketBase dates use a space ("2026-01-02 03:04:05.000Z"); Safari needs the T.
	const parseDate = (value) => new Date(String(value).replace(" ", "T"));

	function formatDate(value) {
		if (!value) return "—";
		const date = parseDate(value);
		return Number.isNaN(date.getTime())
			? String(value)
			: date.toLocaleString("pt-BR", { dateStyle: "short", timeStyle: "short" });
	}

	function relativeTime(value) {
		if (!value) return "nunca";
		const time = parseDate(value).getTime();
		if (Number.isNaN(time)) return String(value);
		const seconds = Math.round((Date.now() - time) / 1000);
		const future = seconds < 0;
		const abs = Math.abs(seconds);
		const amount =
			abs < 60 ? `${abs} s` : abs < 3600 ? `${Math.floor(abs / 60)} min` : abs < 86400 ? `${Math.floor(abs / 3600)} h` : `${Math.floor(abs / 86400)} d`;
		return future ? `em ${amount}` : `há ${amount}`;
	}

	function showAccount() {
		const target = $("account-email");
		const current = session();
		if (target && current && current.record) target.textContent = current.record.email || "";
	}

	function setupNav() {
		showAccount();
		const signout = $("signout");
		if (signout)
			signout.addEventListener("click", () => {
				clearSession();
				sessionStorage.removeItem(NEXT_KEY);
				location.replace("/");
			});
	}

	// ---- sign-in ----------------------------------------------------------

	function signIn() {
		const next = safeNext(new URLSearchParams(location.search).get("next"));
		// Kept for the Megamind (OIDC) sign-in, which comes back to "/".
		if (next) sessionStorage.setItem(NEXT_KEY, next);
		const current = session();
		if (current && tokenFresh(current.token)) return afterSignIn();

		const passwordForm = $("password-form");
		if (passwordForm)
			passwordForm.addEventListener("submit", (event) => {
				event.preventDefault();
				const submit = passwordForm.querySelector("button[type=submit]");
				setStatus("");
				busy(submit, async () => {
					try {
						const data = await call("POST", "/api/collections/users/auth-with-password", {
							identity: $("password-email").value.trim(),
							password: $("password").value,
						});
						saveSession(data);
						afterSignIn();
					} catch (error) {
						setStatus(
							error.status === 400 ? "E-mail ou senha incorretos. Confira e tente novamente." : error.message,
							"error",
						);
					}
				});
			});

		const request = $("code-request");
		const verify = $("code-verify");
		if (!request || !verify) return;
		const SEND_ERROR = "Não foi possível enviar o código agora. Tente novamente em instantes.";
		const CODE_ERROR = "Código inválido ou expirado. Peça um novo código.";
		const codeInput = $("code");
		const resend = $("code-resend");
		let otpId = "";
		let email = "";
		let cooldown = 0;
		let timer = 0;
		let verifying = false;

		const tick = () => {
			resend.disabled = cooldown > 0;
			resend.textContent = cooldown > 0 ? `Reenviar código em ${cooldown}s` : "Reenviar código";
			if (cooldown > 0) {
				cooldown -= 1;
				timer = setTimeout(tick, 1000);
			}
		};

		async function send(button) {
			setStatus("");
			await busy(button, async () => {
				try {
					const data = await call("POST", "/api/collections/users/request-otp", { email });
					otpId = data.otpId;
					$("code-sent-to").textContent = email;
					request.hidden = true;
					verify.hidden = false;
					codeInput.value = "";
					codeInput.focus();
					clearTimeout(timer);
					cooldown = 60;
					tick();
				} catch {
					setStatus(SEND_ERROR, "error");
				}
			});
		}

		async function check() {
			const code = codeInput.value;
			if (verifying || !otpId || code.length !== 6) return;
			verifying = true;
			setStatus("");
			const submit = verify.querySelector("button[type=submit]");
			await busy(submit, async () => {
				try {
					const data = await call("POST", "/api/collections/users/auth-with-otp", { otpId, password: code });
					saveSession(data);
					afterSignIn();
				} catch {
					setStatus(CODE_ERROR, "error");
					codeInput.value = "";
					codeInput.focus();
				}
			});
			verifying = false;
		}

		request.addEventListener("submit", (event) => {
			event.preventDefault();
			email = $("code-email").value.trim();
			if (email) send(request.querySelector("button[type=submit]"));
		});
		verify.addEventListener("submit", (event) => {
			event.preventDefault();
			check();
		});
		codeInput.addEventListener("input", () => {
			codeInput.value = codeInput.value.replace(/\D/g, "").slice(0, 6);
			setStatus("");
			if (codeInput.value.length === 6) check();
		});
		resend.addEventListener("click", () => send(resend));
		$("code-other").addEventListener("click", () => {
			otpId = "";
			clearTimeout(timer);
			cooldown = 0;
			setStatus("");
			verify.hidden = true;
			request.hidden = false;
			$("code-email").focus();
		});
	}

	function forgot() {
		const form = $("forgot-form");
		if (!form) return;
		form.addEventListener("submit", (event) => {
			event.preventDefault();
			const email = $("forgot-email").value.trim();
			setStatus("");
			busy(form.querySelector("button[type=submit]"), async () => {
				try {
					await call("POST", "/api/collections/users/request-password-reset", { email });
					setStatus(`Se houver uma conta para ${email}, enviamos um link para redefinir a senha.`, "ok");
				} catch (error) {
					setStatus(error.status === 429 ? errorLabels.rate_limited : error.message, "error");
				}
			});
		});
	}

	function reset() {
		const form = $("reset-form");
		const token = decodeURIComponent(location.pathname.slice("/reset-password/".length));
		form.addEventListener("submit", (event) => {
			event.preventDefault();
			const password = $("new-password").value;
			const passwordConfirm = $("confirm-password").value;
			if (password.length < 8) return setStatus("Senha muito curta: use pelo menos 8 caracteres.", "error");
			if (password !== passwordConfirm) return setStatus("As senhas não conferem.", "error");
			setStatus("");
			busy(form.querySelector("button[type=submit]"), async () => {
				try {
					await call("POST", "/api/collections/users/confirm-password-reset", { token, password, passwordConfirm });
					form.hidden = true;
					clearSession();
					setStatus("Senha redefinida. Entre com a nova senha.", "ok");
				} catch {
					setStatus("Não foi possível redefinir a senha. O link pode ter expirado. Peça um novo.", "error");
				}
			});
		});
	}

	// ---- devices ----------------------------------------------------------

	const STATUS_LABEL = { active: "Ativo", revoked: "Revogado", expired: "Expirado" };
	const HARNESS_LABEL = { pi: "Pi", "claude-code": "Claude Code", codex: "Codex" };
	const AGENT_ACTIVE_MS = 120000;
	const AGENT_TTL_MS = 60 * 60 * 1000;

	// Live sessions from mm_agents (readable by the signed-in user), newest first.
	async function listAgents() {
		const agents = [];
		for (let page = 1; page <= 20; page++) {
			const data = await call(
				"GET",
				`/api/collections/mm_agents/records?page=${page}&perPage=500&skipTotal=1&sort=-last_seen`,
				undefined,
				true,
			);
			const items = (data && data.items) || [];
			for (const record of items) {
				const lastSeen = record.last_seen || record.updated;
				const age = Date.now() - parseDate(lastSeen).getTime();
				if (!Number.isNaN(age) && age > AGENT_TTL_MS) continue;
				agents.push({
					device: record.device || "",
					sessionId: record.session_id || "",
					label: record.label || String(record.session_id || "").slice(0, 8),
					harness: record.harness || "pi",
					active: Number.isNaN(age) || age <= AGENT_ACTIVE_MS,
				});
			}
			if (items.length < 500) break;
		}
		return agents;
	}

	function devices() {
		if (!requireSession()) return;
		setupNav();
		refreshSession();
		let loaded = false;

		function card(device, agents) {
			const facts = el(
				"dl",
				{ className: "facts small" },
				el("dt", { text: "Criado" }),
				el("dd", { text: formatDate(device.created_at) }),
				el("dt", { text: "Expira" }),
				el("dd", { text: formatDate(device.expires_at) }),
				el("dt", { text: "Último uso" }),
				el("dd", { text: relativeTime(device.last_used_at) }),
			);
			if (device.revoked_at) facts.append(el("dt", { text: "Revogado" }), el("dd", { text: formatDate(device.revoked_at) }));
			const sessions = agents.length
				? el(
						"ul",
						{ className: "sessions" },
						...agents.map((agent) =>
							el(
								"li",
								{},
								el("span", {
									className: "dot" + (agent.active ? " on" : ""),
									role: "img",
									"aria-label": agent.active ? "Agente ativo" : "Agente visto recentemente",
								}),
								el("span", { className: "grow", text: agent.label }),
								el("span", { className: "badge", text: HARNESS_LABEL[agent.harness] || agent.harness }),
							),
						),
					)
				: null;
			let revoke = null;
			if (device.status === "active") {
				revoke = el("button", { type: "button", className: "outline danger-text", text: "Revogar" });
				revoke.addEventListener("click", async () => {
					const ok = await confirmAction(
						`Revogar “${device.label}”?`,
						"O acesso deste computador será bloqueado imediatamente. É preciso um novo cadastro para reativá-lo.",
						"Revogar",
					);
					if (!ok) return;
					setStatus("");
					await busy(revoke, async () => {
						try {
							await call("POST", `${API}/devices/${encodeURIComponent(device.id)}/revoke`, undefined, true);
							await load();
						} catch (error) {
							setStatus(failure(error), "error");
						}
					});
				});
			}
			return el(
				"article",
				{ className: "card stack" },
				el(
					"div",
					{ className: "row" },
					el("h3", { className: "grow", text: device.label }),
					el("span", { className: "badge" + (device.status === "active" ? " on" : ""), text: STATUS_LABEL[device.status] || device.status }),
				),
				el("p", { className: "muted small break", text: `Proprietário: ${device.owner_id}` }),
				facts,
				sessions,
				revoke,
			);
		}

		async function load() {
			const [deviceResult, agentResult] = await Promise.allSettled([
				call("GET", `${API}/devices`, undefined, true),
				listAgents(),
			]);
			$("loading").hidden = true;
			let list = [];
			if (deviceResult.status === "fulfilled") {
				list = (deviceResult.value && deviceResult.value.items) || [];
				setStatus("");
			} else {
				const message = failure(deviceResult.reason);
				if (!message) return;
				setStatus(message, "error");
			}
			const agents = agentResult.status === "fulfilled" ? agentResult.value : [];
			$("agents-unavailable").hidden = agentResult.status === "fulfilled";
			const active = list.filter((device) => device.status === "active");
			const inactive = list.filter((device) => device.status !== "active");
			const agentsFor = (id) => agents.filter((agent) => agent.device === id);

			const connect = $("connect");
			if (!loaded) connect.open = active.length === 0;
			connect.hidden = false;
			loaded = true;

			const failed = deviceResult.status !== "fulfilled";
			$("empty").hidden = failed || list.length > 0;
			$("active").hidden = list.length === 0;
			$("active-title").textContent = `Ativos (${active.length})`;
			$("active-none").hidden = active.length > 0;
			$("active-list").replaceChildren(...active.map((device) => card(device, agentsFor(device.id))));
			$("inactive").hidden = inactive.length === 0;
			$("inactive-title").textContent = `Revogados ou expirados (${inactive.length})`;
			$("inactive-list").replaceChildren(...inactive.map((device) => card(device, agentsFor(device.id))));
		}

		$("refresh").addEventListener("click", () => busy($("refresh"), load));
		load();
	}

	// ---- device approval --------------------------------------------------

	// Crockford base32 accepted by the enrollment endpoints (no I, L, O, U).
	const CODE_ALPHABET = "0123456789ABCDEFGHJKMNPQRSTVWXYZ";
	const CODE_LENGTH = 12;
	const normalizeCode = (value) =>
		Array.from(String(value).toUpperCase().replace(/[IL]/g, "1").replace(/O/g, "0"))
			.filter((char) => CODE_ALPHABET.includes(char))
			.join("")
			.slice(0, CODE_LENGTH);

	function approve() {
		const current = requireSession();
		if (!current) return;
		setupNav();
		refreshSession();
		const input = $("device-code");
		const inspectButton = $("inspect");
		let code = "";
		let inspection = null;

		function step(index) {
			$("code-form").hidden = index !== 0;
			$("check").hidden = index !== 1;
			$("result").hidden = index !== 2;
			for (let i = 0; i < 3; i++) {
				const item = $(`step-${i}`);
				if (i === index) item.setAttribute("aria-current", "step");
				else item.removeAttribute("aria-current");
				item.className = i < index ? "done" : "";
			}
		}

		function setCode(value) {
			code = normalizeCode(value);
			input.value = code;
			inspectButton.disabled = code.length !== CODE_LENGTH;
		}

		async function inspect() {
			if (code.length !== CODE_LENGTH) return setStatus("Digite o código de 12 caracteres exibido no computador.", "error");
			setStatus("");
			await busy(inspectButton, async () => {
				try {
					inspection = await call("POST", `${API}/devices/enrollments/inspect`, { user_code: code }, true);
				} catch (error) {
					inspection = null;
					const message = failure(error);
					if (message) setStatus(message, "error");
					return;
				}
				const account = session();
				$("check-label").textContent = inspection.label;
				$("check-account").textContent = (account && account.record && (account.record.email || account.record.id)) || "";
				$("check-expires").textContent = `${formatDate(inspection.expires_at)} (${relativeTime(inspection.expires_at)})`;
				const pending = inspection.status === "pending";
				$("check-pending").hidden = !pending;
				$("check-closed").hidden = pending;
				$("check-closed").textContent = pending ? "" : `Esta solicitação não está mais pendente (estado: ${inspection.status}).`;
				step(1);
				if (pending) $("approve").focus();
			});
			inspectButton.disabled = code.length !== CODE_LENGTH;
		}

		async function decide(decision) {
			setStatus("");
			await busy([$("approve"), $("deny"), $("restart")], async () => {
				try {
					if (decision === "approved")
						await call("POST", `${API}/devices/enrollments/approve`, { user_code: code, confirm: true }, true);
					else await call("POST", `${API}/devices/enrollments/deny`, { user_code: code }, true);
				} catch (error) {
					const message = failure(error);
					if (message) setStatus(message, "error");
					return;
				}
				inspection = null;
				$("result-title").textContent = decision === "approved" ? "Dispositivo autorizado" : "Solicitação negada";
				$("result-text").textContent =
					decision === "approved"
						? "Volte ao terminal: o instalador conclui a configuração sozinho. Nenhuma credencial foi enviada a este navegador."
						: "Volte ao terminal: o computador não receberá acesso e o instalador pode ser interrompido.";
				step(2);
			});
		}

		function restart() {
			inspection = null;
			setCode("");
			setStatus("");
			step(0);
			input.focus();
		}

		input.addEventListener("input", () => {
			setCode(input.value);
			setStatus("");
			if (code.length === CODE_LENGTH) inspect();
		});
		$("code-form").addEventListener("submit", (event) => {
			event.preventDefault();
			inspect();
		});
		$("approve").addEventListener("click", () => decide("approved"));
		$("deny").addEventListener("click", async () => {
			if (!inspection) return;
			const ok = await confirmAction(
				"Negar esta solicitação?",
				`O computador “${inspection.label}” não receberá acesso e o código será invalidado.`,
				"Negar acesso",
			);
			if (ok) decide("denied");
		});
		$("restart").addEventListener("click", restart);
		$("again").addEventListener("click", restart);

		// /devices/approve?code=XXXX: prefill, drop the code from the address bar,
		// and show the request for review. Nothing is approved without a click.
		const params = new URLSearchParams(location.search);
		const prefill = params.get("code") || params.get("user_code");
		step(0);
		if (prefill) {
			history.replaceState(null, "", location.pathname);
			setCode(prefill);
			if (code.length === CODE_LENGTH) inspect();
		} else {
			setCode("");
			input.focus();
		}
	}

	const pages = { signin: signIn, forgot, reset, devices, approve };
	const run = pages[body.dataset.page];
	if (run) run();
})();
