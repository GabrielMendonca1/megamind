import { atom } from "nanostores"

export interface ContainerGroup {
	key: string
	label: string
	rank: number
}

export const PINNED_GROUP_KEY = "__pinned"

const LEGACY_FOUNDERS = ["arca", "daniel-telles-2003", "enzo", "mean", "colonna", "gabriel"].sort(
	(a, b) => b.length - a.length
)

export function getContainerGroup(name: string): ContainerGroup {
	if (name.startsWith("coolify")) {
		return { key: "coolify", label: "Coolify (plataforma)", rank: 2 }
	}
	if (name.startsWith("beszel")) {
		return { key: "observabilidade", label: "Observabilidade", rank: 3 }
	}
	if (name.startsWith("arca-")) {
		const rest = name.slice(5)
		for (const founder of LEGACY_FOUNDERS) {
			if (rest === founder || rest.startsWith(`${founder}-`)) {
				const slug = rest.slice(founder.length + 1).split("-")[0]
				if (!slug) break
				return { key: `legacy:${founder}/${slug}`, label: `Omni - ${founder}/${slug}`, rank: 0 }
			}
		}
	}
	if (name.startsWith("omni-")) {
		const tenant = name.slice(5).split("-")[0]
		if (tenant) {
			return { key: `omni:${tenant}`, label: `Omni - ${tenant}`, rank: 1 }
		}
	}
	return { key: "outros", label: "Outros", rank: 4 }
}

export function compareGroups(a: ContainerGroup, b: ContainerGroup) {
	return a.rank - b.rank || a.label.localeCompare(b.label)
}

const PINNED_KEY = "besz-omni-pinned-containers"
const COLLAPSED_KEY = "besz-omni-collapsed-groups"

function loadList(key: string): string[] {
	if (typeof localStorage === "undefined") return []
	try {
		const value = JSON.parse(localStorage.getItem(key) ?? "[]")
		return Array.isArray(value) ? value : []
	} catch (_e) {
		return []
	}
}

function saveList(key: string, value: string[]) {
	if (typeof localStorage === "undefined") return
	localStorage.setItem(key, JSON.stringify(value))
}

export const $pinnedContainers = atom<string[]>(loadList(PINNED_KEY))
export const $collapsedGroups = atom<string[]>(loadList(COLLAPSED_KEY))
export const $groupFilter = atom<string>("")

function toggle(store: typeof $pinnedContainers, key: string, value: string) {
	const current = store.get()
	const next = current.includes(value) ? current.filter((v) => v !== value) : [...current, value]
	store.set(next)
	saveList(key, next)
}

export function togglePinnedContainer(name: string) {
	toggle($pinnedContainers, PINNED_KEY, name)
}

export function toggleCollapsedGroup(groupKey: string) {
	toggle($collapsedGroups, COLLAPSED_KEY, groupKey)
}

export function filterByGroup(groupKey: string) {
	$groupFilter.set(groupKey)
	if ($collapsedGroups.get().includes(groupKey)) {
		toggleCollapsedGroup(groupKey)
	}
}
