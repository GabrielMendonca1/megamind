/**
 * Open tasks read from the STATUS.md of a project repo. The repo is the single
 * source of truth: the Mainframe only parses and shows what is written there,
 * never stores or edits a task.
 */
export interface OpenTask {
	/** Nearest Markdown heading above the item, or `null` outside any section. */
	section: string | null
	text: string
}

/** Unchecked Markdown checklist item: `- [ ] ...` or `* [ ] ...`. */
const OPEN_ITEM = /^\s{0,8}[-*+]\s+\[\s\]\s+(.+)$/
const HEADING = /^\s{0,3}(#{1,6})\s+(.+?)\s*#*\s*$/
/** Fence of a code block (``` or ~~~), whose contents are ignored. */
const FENCE = /^\s{0,3}(`{3,}|~{3,})/
/** Defensive cap: a pathological STATUS.md must not freeze the list. */
const MAX_TASKS = 500

/** Strips the inline Markdown that would otherwise show as literal punctuation. */
function plain(text: string): string {
	return text
		.replace(/`([^`]+)`/g, "$1")
		.replace(/!?\[([^\]]*)\]\([^)]*\)/g, "$1")
		.replace(/\*\*([^*]+)\*\*/g, "$1")
		.replace(/(^|\W)[*_]([^*_]+)[*_](?=\W|$)/g, "$1$2")
		.trim()
}

/** Pure parser: no network, no state — safe to call on every render. */
export function parseOpenTasks(markdown: string | null | undefined): OpenTask[] {
	if (!markdown) return []
	const tasks: OpenTask[] = []
	let section: string | null = null
	let fence: string | null = null

	for (const line of markdown.split(/\r?\n/)) {
		const fenced = FENCE.exec(line)
		if (fenced) {
			// A fence only closes with the same marker it opened with.
			if (fence === null) fence = fenced[1][0]
			else if (fenced[1][0] === fence) fence = null
			continue
		}
		if (fence !== null) continue

		const heading = HEADING.exec(line)
		if (heading) {
			section = plain(heading[2]) || null
			continue
		}
		const item = OPEN_ITEM.exec(line)
		if (!item) continue
		const text = plain(item[1])
		if (!text) continue
		tasks.push({ section, text })
		if (tasks.length >= MAX_TASKS) break
	}
	return tasks
}

/** Same tasks, grouped in reading order by the section they belong to. */
export function groupTasksBySection(tasks: OpenTask[]): { section: string | null; tasks: OpenTask[] }[] {
	const groups: { section: string | null; tasks: OpenTask[] }[] = []
	for (const task of tasks) {
		const current = groups.at(-1)
		if (current && current.section === task.section) current.tasks.push(task)
		else groups.push({ section: task.section, tasks: [task] })
	}
	return groups
}
