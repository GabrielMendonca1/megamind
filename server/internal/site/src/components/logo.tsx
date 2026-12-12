import { brandName } from "@/lib/branding"
import { cn } from "@/lib/utils"

import { ArcaLogo } from "./arca-logo"

export function Logo({ className }: { className?: string }) {
	if (globalThis.BESZEL?.MEGAMIND?.tenant === "arca") return <ArcaLogo className={className} />
	return (
		<span
			className={cn(
				"inline-flex h-5 items-center gap-2 text-[0.95rem] font-semibold leading-none tracking-tight",
				className
			)}
		>
			<svg aria-hidden="true" focusable="false" viewBox="0 0 32 32" className="h-full w-auto shrink-0">
				<rect width="32" height="32" rx="7" fill="#0e0e0e" />
				<path
					fill="#fff"
					transform="translate(7.359375 23) scale(1.333333)"
					d="M6.484.109C5.41.109 4.422-.14 3.516-.64 2.609-1.148 1.891-1.852 1.359-2.75.836-3.645.578-4.66.578-5.797c0-1.113.258-2.117.781-3.015.532-.895 1.25-1.598 2.157-2.11.906-.508 1.894-.765 2.968-.765 1.094 0 2.086.257 2.985.765.894.512 1.601 1.215 2.125 2.11.52.898.781 1.902.781 3.015 0 1.137-.262 2.152-.781 3.047-.524.898-1.235 1.602-2.14 2.11-.907.5-1.9.75-2.97.75Zm0-2.062c.696 0 1.305-.156 1.829-.469.53-.312.94-.758 1.234-1.344.3-.582.453-1.257.453-2.03 0-.77-.152-1.442-.453-2.017-.293-.57-.703-1.015-1.234-1.328-.524-.312-1.133-.468-1.829-.468-.699 0-1.312.156-1.843.468-.532.313-.95.758-1.25 1.328-.293.575-.438 1.247-.438 2.016 0 .774.145 1.45.438 2.031.3.586.718 1.032 1.25 1.344.53.313 1.144.469 1.843.469Z"
				/>
			</svg>
			<span>{brandName}</span>
		</span>
	)
}
