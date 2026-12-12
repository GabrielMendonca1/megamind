import type { Column, ColumnDef } from "@tanstack/react-table"
import { Button } from "@/components/ui/button"
import { cn, copyToClipboard, decimalString, formatBytes } from "@/lib/utils"
import type { ContainerRecord } from "@/types"
import { ContainerHealth, ContainerHealthLabels } from "@/lib/enums"
import {
	ContainerIcon,
	CopyIcon,
	CpuIcon,
	FilterIcon,
	LayersIcon,
	MemoryStickIcon,
	MoreHorizontalIcon,
	PinIcon,
	PinOffIcon,
	ScrollTextIcon,
	ShieldCheckIcon,
} from "lucide-react"
import { EthernetIcon, HourglassIcon } from "../ui/icons"
import { Badge } from "../ui/badge"
import { t } from "@lingui/core/macro"
import { Trans } from "@lingui/react/macro"
import { useStore } from "@nanostores/react"
import { $pinnedContainers, filterByGroup, getContainerGroup, togglePinnedContainer } from "@/lib/container-groups"
import {
	DropdownMenu,
	DropdownMenuContent,
	DropdownMenuItem,
	DropdownMenuSeparator,
	DropdownMenuTrigger,
} from "../ui/dropdown-menu"

// Unit names and their corresponding number of seconds for converting docker status strings
const unitSeconds = [
	["s", 1],
	["mi", 60],
	["h", 3600],
	["d", 86400],
	["w", 604800],
	["mo", 2592000],
] as const
// Convert docker status string to number of seconds ("Up X minutes", "Up X hours", etc.)
function getStatusValue(status: string): number {
	const [_, num, unit] = status.split(" ")
	// Docker uses "a" or "an" instead of "1" for singular units (e.g., "Up a minute", "Up an hour")
	const numValue = num === "a" || num === "an" ? 1 : Number(num)
	for (const [unitName, value] of unitSeconds) {
		if (unit.startsWith(unitName)) {
			return numValue * value
		}
	}
	return 0
}

export type HealthTone = "ok" | "warn" | "bad"

export function containerHealthTone(record: ContainerRecord): HealthTone {
	if (!record.status?.startsWith("Up")) {
		return "bad"
	}
	if (record.health === ContainerHealth.Unhealthy) {
		return "bad"
	}
	if (record.health === ContainerHealth.Healthy) {
		return "ok"
	}
	return "warn"
}

export const healthToneClass: Record<HealthTone, string> = {
	ok: "bg-green-500",
	warn: "bg-amber-500",
	bad: "bg-red-500",
}

export const containerChartCols: ColumnDef<ContainerRecord>[] = [
	{
		id: "name",
		minSize: 320,
		sortingFn: (a, b) => a.original.name.localeCompare(b.original.name),
		accessorFn: (record) => record.name,
		header: ({ column }) => <HeaderButton column={column} name={t`Name`} Icon={ContainerIcon} />,
		cell: ({ row, getValue }) => {
			return (
				<span className="ms-1.5 xl:w-80 flex items-center gap-2 truncate">
					<span className={cn("size-2 shrink-0 rounded-full", healthToneClass[containerHealthTone(row.original)])} />
					<span className="truncate">{getValue() as string}</span>
				</span>
			)
		},
	},
	{
		id: "cpu",
		accessorFn: (record) => record.cpu,
		invertSorting: true,
		header: ({ column }) => <HeaderButton column={column} name={t`CPU`} Icon={CpuIcon} />,
		cell: ({ getValue }) => {
			const val = getValue() as number
			return <span className="ms-1 tabular-nums">{`${decimalString(val, val >= 10 ? 1 : 2)}%`}</span>
		},
	},
	{
		id: "memory",
		accessorFn: (record) => record.memory,
		invertSorting: true,
		header: ({ column }) => <HeaderButton column={column} name={t`Memory`} Icon={MemoryStickIcon} />,
		cell: ({ getValue }) => {
			const val = getValue() as number
			const formatted = formatBytes(val, false, undefined, true)
			return (
				<span className="ms-1 tabular-nums">{`${decimalString(formatted.value, formatted.value >= 10 ? 1 : 2)} ${formatted.unit}`}</span>
			)
		},
	},
	{
		id: "net",
		accessorFn: (record) => record.net,
		invertSorting: true,
		header: ({ column }) => <HeaderButton column={column} name={t`Net`} Icon={EthernetIcon} />,
		minSize: 112,
		cell: ({ getValue }) => {
			const val = getValue() as number
			const formatted = formatBytes(val, true, undefined, false)
			return (
				<div className="ms-1 tabular-nums">{`${decimalString(formatted.value, formatted.value >= 10 ? 1 : 2)} ${formatted.unit}`}</div>
			)
		},
	},
	{
		id: "health",
		invertSorting: true,
		accessorFn: (record) => record.health,
		header: ({ column }) => <HeaderButton column={column} name={t`Health`} Icon={ShieldCheckIcon} />,
		minSize: 121,
		cell: ({ row, getValue }) => {
			const healthValue = getValue() as number
			const healthStatus = ContainerHealthLabels[healthValue] || "Unknown"
			return (
				<Badge variant="outline" className="dark:border-white/12">
					<span
						className={cn("size-2 me-1.5 rounded-full", healthToneClass[containerHealthTone(row.original)], {
							"ring-2 ring-red-500/30": healthValue === ContainerHealth.Unhealthy,
						})}
					></span>
					{healthStatus}
				</Badge>
			)
		},
	},
	{
		id: "status",
		accessorFn: (record) => record.status,
		invertSorting: true,
		sortingFn: (a, b) => getStatusValue(a.original.status) - getStatusValue(b.original.status),
		header: ({ column }) => <HeaderButton column={column} name={t`Status`} Icon={HourglassIcon} />,
		cell: ({ getValue }) => {
			return <span className="ms-1 w-25 block truncate">{getValue() as string}</span>
		},
	},
	{
		id: "image",
		accessorFn: (record) => record.image,
		sortingFn: (a, b) => a.original.image.localeCompare(b.original.image),
		minSize: 180,
		header: ({ column }) => <HeaderButton column={column} name={t`Image`} Icon={LayersIcon} />,
		cell: ({ getValue }) => {
			return (
				<span className="ms-1 max-w-50 block truncate text-muted-foreground" title={getValue() as string}>
					{getValue() as string}
				</span>
			)
		},
	},
	{
		id: "actions",
		size: 50,
		minSize: 50,
		enableSorting: false,
		header: () => <span className="sr-only">{t`Actions`}</span>,
		cell: ({ row }) => <ContainerActions container={row.original} />,
	},
]

function ContainerActions({ container }: { container: ContainerRecord }) {
	const pinned = useStore($pinnedContainers)
	const isPinned = pinned.includes(container.name)
	const group = getContainerGroup(container.name)

	return (
		<div className="flex justify-end">
			<DropdownMenu>
				<DropdownMenuTrigger asChild>
					<Button variant="ghost" size="icon" className="size-8" onClick={(e) => e.stopPropagation()}>
						<span className="sr-only">
							<Trans>Open menu</Trans>
						</span>
						<MoreHorizontalIcon className="size-4" />
					</Button>
				</DropdownMenuTrigger>
				<DropdownMenuContent align="end">
					<DropdownMenuItem onClick={() => copyToClipboard(container.name)}>
						<CopyIcon className="me-2.5 size-4" />
						<Trans>Copy name</Trans>
					</DropdownMenuItem>
					<DropdownMenuItem onClick={() => copyToClipboard(`docker logs -f --tail 200 ${container.name}`)}>
						<ScrollTextIcon className="me-2.5 size-4" />
						<Trans>Copy logs command</Trans>
					</DropdownMenuItem>
					<DropdownMenuItem onClick={() => copyToClipboard(`docker restart ${container.name}`)}>
						<CopyIcon className="me-2.5 size-4" />
						<Trans>Copy restart command</Trans>
					</DropdownMenuItem>
					<DropdownMenuSeparator />
					<DropdownMenuItem onClick={() => filterByGroup(group.key)}>
						<FilterIcon className="me-2.5 size-4" />
						<Trans>Filter by this group</Trans>
					</DropdownMenuItem>
					<DropdownMenuItem onClick={() => togglePinnedContainer(container.name)}>
						{isPinned ? <PinOffIcon className="me-2.5 size-4" /> : <PinIcon className="me-2.5 size-4" />}
						{isPinned ? <Trans>Unpin</Trans> : <Trans>Pin</Trans>}
					</DropdownMenuItem>
				</DropdownMenuContent>
			</DropdownMenu>
		</div>
	)
}

function HeaderButton({
	column,
	name,
	Icon,
}: {
	column: Column<ContainerRecord>
	name: string
	Icon: React.ElementType
}) {
	const isSorted = column.getIsSorted()
	return (
		<Button
			className={cn(
				"h-9 px-3 flex items-center gap-2 duration-50",
				isSorted && "bg-accent/70 light:bg-accent text-accent-foreground/90"
			)}
			variant="ghost"
			onClick={() => column.toggleSorting(column.getIsSorted() === "asc")}
		>
			{Icon && <Icon className="size-4" />}
			{name}
		</Button>
	)
}
