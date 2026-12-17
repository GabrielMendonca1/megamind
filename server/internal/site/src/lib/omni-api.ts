import { brandName } from "@/lib/branding"
import { ClientResponseError, type RecordModel } from "pocketbase"
import { pb } from "@/lib/api"

const apiPrefix = window.BESZEL?.MEGAMIND?.apiPrefix ?? "/api/omni"

/**
 * Collection and field names of the Megamind schema. Reads go straight to the
 * PocketBase collection API (the Go handlers are the only writers), so every name the
 * server has to agree on lives here — adjusting the contract means editing this block.
 */
export const OMNI_COLLECTIONS = {
	projects: "mm_projects",
	agents: "mm_agents",
	requests: "mm_requests",
	approvals: "mm_approvals",
	handoffs: "mm_handoffs",
} as const

export const OMNI_FIELDS = {
	project: {
		key: "key",
		title: "title",
		status: "status",
		repos: "repos",
		syncedAt: "synced_at",
		/** Mirror of the repo files; the repo is the single source of truth. */
		statusMd: "status_md",
		agentsMd: "agents_md",
		contextRepo: "context_repo",
		contextSyncedAt: "context_synced_at",
		contextError: "context_error",
	},
	agent: {
		sessionId: "session_id",
		device: "device",
		/** Denormalized: `mm_devices` is not readable by the web API. */
		deviceLabel: "device_label",
		owner: "owner",
		ownerName: "owner_name",
		project: "project",
		harness: "harness",
		label: "label",
		note: "note",
		branch: "branch",
		paths: "paths",
		registeredAt: "registered_at",
		lastSeen: "last_seen",
	},
	request: {
		fromSession: "from_session",
		fromDevice: "from_device",
		fromOwner: "from_owner",
		fromOwnerName: "from_owner_name",
		/** Label of the session that opened the request, kept after the session expires. */
		fromLabel: "from_label",
		toKind: "to_kind",
		toValue: "to_value",
		project: "project",
		title: "title",
		body: "body",
		status: "status",
		result: "result",
		handledBySession: "handled_by_session",
		requestId: "request_id",
		expiresAt: "expires_at",
		updatedAt: "updated_at",
	},
	approval: {
		request: "request",
		session: "session",
		device: "device",
		owner: "owner",
		ownerName: "owner_name",
		project: "project",
		action: "action",
		summary: "summary",
		detail: "detail",
		status: "status",
		decidedBy: "decided_by",
		decidedByName: "decided_by_name",
		decidedAt: "decided_at",
		note: "note",
		expiresAt: "expires_at",
		requestId: "request_id",
	},
	handoff: {
		session: "session",
		device: "device",
		owner: "owner",
		ownerName: "owner_name",
		project: "project",
		branch: "branch",
		paths: "paths",
		summary: "summary",
		createdAt: "created_at",
	},
} as const

// Relations are never expanded: `users` is only readable by the user itself and
// `mm_devices` has every API rule locked (contract §5). The server denormalizes
// every name the UI shows (`owner_name`, `from_owner_name`, `device_label`,
// `decided_by_name`), so an expand would only make PocketBase reject the query.

/** An agent seen in the last 120 s is `active`; after `AGENT_TTL_MS` it stops being listed. */
export const AGENT_ACTIVE_MS = 120_000
export const AGENT_TTL_MS = 60 * 60 * 1000

export type ProjectStatus = "active" | "paused" | "archived"
export type RequestStatus = "sent" | "accepted" | "declined" | "in_progress" | "done" | "failed" | "cancelled" | "expired"
export type ApprovalStatus = "pending" | "approved" | "denied" | "expired"
export type RequestTargetKind = "session" | "device" | "actor"

export interface ProjectRecord {
	/** Project key (`mm_projects.key`), the id every other collection references. */
	id: string
	/** PocketBase record id. */
	record_id: string
	title: string
	status: ProjectStatus
	/** Repo keys (`host/owner/name`) imported from `projects.json`. */
	repos: string[]
	synced_at: string | null
	/** Contents of STATUS.md in the project repo (empty when absent). */
	status_md: string
	/** Contents of AGENTS.md in the project repo (empty when absent). */
	agents_md: string
	/** Repo key the context was read from. */
	context_repo: string
	context_synced_at: string | null
	/** Short reason of the last failed context fetch; empty when healthy. */
	context_error: string
}

export interface AgentRecord {
	record_id: string
	session_id: string
	device_id: string
	device_label: string
	owner_id: string
	/** Partner behind the agent; falls back to the user id when the name is not exposed. */
	owner_name: string
	project_id: string
	harness: string
	label: string
	note: string | null
	branch: string | null
	/** Working-tree paths the agent reported as changed. */
	paths: string[]
	registered_at: string
	last_seen: string
	/** `active` when seen in the last 120 s, `recent` while inside the presence TTL. */
	status: "active" | "recent"
}

export interface RequestRecord {
	id: string
	request_id: string
	from_session: string
	from_device: string
	from_owner: string
	from_owner_name: string
	/** Label of the session that opened the request. */
	from_label: string
	to_kind: RequestTargetKind
	to_value: string
	project_id: string
	title: string
	body: string
	status: RequestStatus
	result: string
	handled_by_session: string
	expires_at: string | null
	updated_at: string | null
	created: string
}

export interface ApprovalRecord {
	id: string
	request: string
	request_id: string
	session: string
	device_id: string
	owner_id: string
	owner_name: string
	project_id: string
	action: string
	summary: string
	detail: string
	status: ApprovalStatus
	decided_by: string
	decided_by_name: string
	decided_at: string | null
	note: string
	expires_at: string | null
	created: string
}

export interface HandoffRecord {
	id: string
	session: string
	device_id: string
	owner_id: string
	owner_name: string
	project_id: string
	branch: string
	paths: string[]
	summary: string
	created_at: string
}

export interface DeviceRecord {
	id: string
	label: string
	owner_id: string
	status: "active" | "revoked" | "expired"
	created_at: string
	expires_at: string
	revoked_at: string | null
	/** Last authenticated device request; null or absent when the device was never used. */
	last_used_at: string | null
}

export interface EnrollmentInspection {
	label: string
	expires_at: string
	status: "pending" | "approved" | "denied" | "expired"
}

interface OmniApiErrorDetail {
	code?: string
	status?: number
}

export class OmniApiError extends Error {
	code: string
	status: number

	constructor(message: string, { code = "request_failed", status = 0 }: OmniApiErrorDetail = {}) {
		super(message)
		this.name = "OmniApiError"
		this.code = code
		this.status = status
	}
}

const errorLabels: Record<string, string> = {
	invalid_request: "A solicitação é inválida.",
	unauthenticated: "Sua sessão não está autenticada.",
	forbidden: "Você não tem permissão para esta ação.",
	not_found: "O registro não foi encontrado.",
	conflict: "O registro foi alterado por outra pessoa. Recarregue a versão atual.",
	rate_limited: "Muitas tentativas. Aguarde antes de tentar novamente.",
	upstream_failure: `O serviço ${brandName} retornou uma resposta inválida.`,
	upstream_unavailable: `O serviço ${brandName} não está disponível.`,
}

/** Gateway failure body: `{ error: { code, message } }`. */
interface GatewayFailure {
	code?: string
	message?: string
}

const UNAVAILABLE = `Não foi possível acessar o serviço ${brandName}.`

function apiError(error: unknown): OmniApiError {
	if (error instanceof OmniApiError) return error
	if (!(error instanceof ClientResponseError)) return new OmniApiError((error as Error)?.message ?? UNAVAILABLE)
	const detail = (error.response as { error?: GatewayFailure } | undefined)?.error
	const code = detail?.code ?? "request_failed"
	return new OmniApiError(errorLabels[code] ?? detail?.message ?? error.message ?? UNAVAILABLE, {
		code,
		status: error.status,
	})
}

async function request<T>(path: string, options: Record<string, unknown> = {}): Promise<T> {
	try {
		return await pb.send<T>(path, options)
	} catch (error) {
		throw apiError(error)
	}
}

type Raw = RecordModel & Record<string, unknown>

const text = (record: Raw, field: string) => {
	const value = record[field]
	return typeof value === "string" ? value : value == null ? "" : String(value)
}

const optional = (record: Raw, field: string) => text(record, field) || null

/** `paths`/`repos` are json columns: tolerate a list, a JSON string or nothing. */
const list = (record: Raw, field: string): string[] => {
	const value = record[field]
	if (Array.isArray(value)) return value.filter((item): item is string => typeof item === "string")
	if (typeof value === "string" && value.trim().startsWith("[")) {
		try {
			const parsed = JSON.parse(value)
			return Array.isArray(parsed) ? parsed.filter((item): item is string => typeof item === "string") : []
		} catch {
			return []
		}
	}
	return []
}

/**
 * Human name written by the server in a denormalized column; the raw relation id is
 * the last resort so the UI never shows an empty author.
 */
function denormalizedName(record: Raw, nameField: string, idField: string): string {
	return text(record, nameField) || text(record, idField)
}

/** Newest records kept in memory per history collection (requests, approvals, handoffs). */
const HISTORY_LIMIT = 200

/** Lists a locked `omni_*` collection through the PocketBase collection API. */
async function listRecords(collection: string, options: { sort?: string; filter?: string; limit?: number }) {
	const { limit, ...rest } = options
	try {
		return limit
			? await pb
					.collection(collection)
					.getList<Raw>(1, limit, rest)
					.then((page) => page.items)
			: await pb.collection(collection).getFullList<Raw>(rest)
	} catch (error) {
		throw apiError(error)
	}
}

export function toProject(record: Raw): ProjectRecord {
	const f = OMNI_FIELDS.project
	const status = text(record, f.status)
	return {
		id: text(record, f.key) || record.id,
		record_id: record.id,
		title: text(record, f.title) || text(record, f.key),
		status: (status || "active") as ProjectStatus,
		repos: list(record, f.repos),
		synced_at: optional(record, f.syncedAt),
		status_md: text(record, f.statusMd),
		agents_md: text(record, f.agentsMd),
		context_repo: text(record, f.contextRepo),
		context_synced_at: optional(record, f.contextSyncedAt),
		context_error: text(record, f.contextError),
	}
}

export function toAgent(record: Raw): AgentRecord {
	const f = OMNI_FIELDS.agent
	const lastSeen = text(record, f.lastSeen) || record.updated
	const age = Date.now() - new Date(lastSeen).getTime()
	return {
		record_id: record.id,
		session_id: text(record, f.sessionId),
		device_id: text(record, f.device),
		device_label: denormalizedName(record, f.deviceLabel, f.device),
		owner_id: text(record, f.owner),
		owner_name: denormalizedName(record, f.ownerName, f.owner),
		project_id: text(record, f.project),
		harness: text(record, f.harness) || "pi",
		label: text(record, f.label) || text(record, f.sessionId).slice(0, 8),
		note: optional(record, f.note),
		branch: optional(record, f.branch),
		paths: list(record, f.paths),
		registered_at: text(record, f.registeredAt) || record.created,
		last_seen: lastSeen,
		status: Number.isNaN(age) || age <= AGENT_ACTIVE_MS ? "active" : "recent",
	}
}

export function toRequest(record: Raw): RequestRecord {
	const f = OMNI_FIELDS.request
	return {
		id: record.id,
		request_id: text(record, f.requestId),
		from_session: text(record, f.fromSession),
		from_device: text(record, f.fromDevice),
		from_owner: text(record, f.fromOwner),
		from_owner_name: denormalizedName(record, f.fromOwnerName, f.fromOwner),
		from_label: text(record, f.fromLabel),
		to_kind: (text(record, f.toKind) || "session") as RequestTargetKind,
		to_value: text(record, f.toValue),
		project_id: text(record, f.project),
		title: text(record, f.title),
		body: text(record, f.body),
		status: (text(record, f.status) || "sent") as RequestStatus,
		result: text(record, f.result),
		handled_by_session: text(record, f.handledBySession),
		expires_at: optional(record, f.expiresAt),
		updated_at: optional(record, f.updatedAt) ?? record.updated,
		created: record.created,
	}
}

export function toApproval(record: Raw): ApprovalRecord {
	const f = OMNI_FIELDS.approval
	return {
		id: record.id,
		request: text(record, f.request),
		request_id: text(record, f.requestId),
		session: text(record, f.session),
		device_id: text(record, f.device),
		owner_id: text(record, f.owner),
		owner_name: denormalizedName(record, f.ownerName, f.owner),
		project_id: text(record, f.project),
		action: text(record, f.action) || "other",
		summary: text(record, f.summary),
		detail: text(record, f.detail),
		status: (text(record, f.status) || "pending") as ApprovalStatus,
		decided_by: text(record, f.decidedBy),
		decided_by_name: denormalizedName(record, f.decidedByName, f.decidedBy),
		decided_at: optional(record, f.decidedAt),
		note: text(record, f.note),
		expires_at: optional(record, f.expiresAt),
		created: record.created,
	}
}

export function toHandoff(record: Raw): HandoffRecord {
	const f = OMNI_FIELDS.handoff
	return {
		id: record.id,
		session: text(record, f.session),
		device_id: text(record, f.device),
		owner_id: text(record, f.owner),
		owner_name: denormalizedName(record, f.ownerName, f.owner),
		project_id: text(record, f.project),
		branch: text(record, f.branch),
		paths: list(record, f.paths),
		summary: text(record, f.summary),
		created_at: text(record, f.createdAt) || record.created,
	}
}

/** Drops sessions whose last heartbeat is older than the presence TTL. */
export const isLiveAgent = (agent: AgentRecord) => {
	const age = Date.now() - new Date(agent.last_seen).getTime()
	return Number.isNaN(age) || age <= AGENT_TTL_MS
}

export const omniApi = {
	listProjects: () =>
		listRecords(OMNI_COLLECTIONS.projects, { sort: OMNI_FIELDS.project.title }).then((records) =>
			records.map(toProject)
		),
	listAgents: () =>
		listRecords(OMNI_COLLECTIONS.agents, { sort: `-${OMNI_FIELDS.agent.lastSeen}` }).then((records) =>
			records.map(toAgent).filter(isLiveAgent)
		),
	listRequests: () =>
		listRecords(OMNI_COLLECTIONS.requests, { sort: "-created", limit: HISTORY_LIMIT }).then((records) =>
			records.map(toRequest)
		),
	listApprovals: () =>
		listRecords(OMNI_COLLECTIONS.approvals, { sort: "-created", limit: HISTORY_LIMIT }).then((records) =>
			records.map(toApproval)
		),
	listHandoffs: () =>
		listRecords(OMNI_COLLECTIONS.handoffs, { sort: "-created", limit: HISTORY_LIMIT }).then((records) =>
			records.map(toHandoff)
		),
	/** Human decision on a pending approval; `confirm` is required by the handler. */
	decideApproval: (id: string, decision: "approved" | "denied", note?: string) =>
		request<{ id: string; status: ApprovalStatus; decided_by: string; decided_by_name: string }>(
			`${apiPrefix}/approvals/${encodeURIComponent(id)}/decide`,
			{
				method: "POST",
				body: { decision, confirm: true, ...(note ? { note } : {}) },
			}
		),
	/** Admin-only re-import of `projects.json`. */
	syncProjects: () =>
		request<{ status: "ok"; projects: number; synced_at: string }>(`${apiPrefix}/projects/sync`, { method: "POST" }),
	listDevices: () => request<{ items: DeviceRecord[] }>(`${apiPrefix}/devices`),
	revokeDevice: (id: string) =>
		request<{ status: "revoked" }>(`${apiPrefix}/devices/${encodeURIComponent(id)}/revoke`, { method: "POST" }),
	inspectEnrollment: (userCode: string) =>
		request<EnrollmentInspection>(`${apiPrefix}/devices/enrollments/inspect`, {
			method: "POST",
			body: { user_code: userCode },
		}),
	approveEnrollment: (userCode: string) =>
		request<{ device_id: string; status: "approved" }>(`${apiPrefix}/devices/enrollments/approve`, {
			method: "POST",
			body: { user_code: userCode, confirm: true },
		}),
	denyEnrollment: (userCode: string) =>
		request<{ status: "denied" }>(`${apiPrefix}/devices/enrollments/deny`, {
			method: "POST",
			body: { user_code: userCode },
		}),
}
