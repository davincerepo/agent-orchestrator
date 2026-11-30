import { useTranslation } from "react-i18next";
import { useTerminalModelParameters } from "../hooks/useTerminalModelParameters";

export function TerminalModelParameters({ sessionId, generation, enabled, hostId }: {
	sessionId: string;
	generation: string;
	enabled: boolean;
	hostId?: string;
}) {
	const { t } = useTranslation();
	const query = useTerminalModelParameters(sessionId, generation, enabled, hostId);
	// Never present an earlier successful read as confirmed after a failed
	// refresh, or while this visit is still checking native history.
	const data = enabled && !query.isError && !query.isFetching ? query.data : undefined;
	if (data?.supported === false) return null;
	const status = !enabled ? t("terminal.parameters.waiting") : query.isFetching ? t("terminal.parameters.checking")
		: query.isError ? t("terminal.parameters.unconfirmed") : t("terminal.parameters.saved");
	const fast = data?.serviceTier === "priority" ? t("command.on") : data?.serviceTier === "default" ? t("command.off") : t("activity.unknown");
	return (
		<div
			className="flex shrink-0 flex-wrap items-center gap-x-3 gap-y-1 border-b border-border px-3 py-1 text-xs text-muted-foreground"
			data-testid="terminal-model-parameters"
			role="status"
			title={t("terminal.parameters.hint")}
		>
			<span>{status}</span>
			<span className="break-all">{t("agentSwitch.model")}: {data?.model || t("activity.unknown")}</span>
			<span>{t("agentSwitch.effort")}: {data?.reasoningEffort || t("activity.unknown")}</span>
			<span>{t("usage.speed.fast")}: {fast}</span>
		</div>
	);
}
