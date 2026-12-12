import { brandName } from "@/lib/branding"
import { useLingui } from "@lingui/react/macro"
import { memo, useEffect, useMemo } from "react"
import ContainersTreemap from "@/components/containers-treemap"
import { ActiveAlerts } from "@/components/active-alerts"

export default memo(() => {
	const { t } = useLingui()

	useEffect(() => {
		document.title = brandName
	}, [t])

	return useMemo(
		() => (
			<div className="flex h-[calc(100dvh-5.5rem)] min-h-[28rem] flex-col gap-3 pb-4 md:h-[calc(100dvh-6rem)]">
				<ActiveAlerts />
				<ContainersTreemap />
			</div>
		),
		[]
	)
})
