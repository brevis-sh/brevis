import { useT } from "../i18n";
import { Icon } from "./icon";

/**
 * Where an endpoint or a stream stands as a tool of the engine's MCP endpoint:
 * what its page answers under `mcp` when it asked to be one (an `mcp:` block),
 * null when it did not.
 */
export type McpTool = { tool: string; group: string; listed: boolean; reason: string; detail: string };

// The reasons the catalog can say; one a newer engine adds reads as a refusal.
const REASONS = ["mcp_off", "group_off", "not_callable", "tenant_unset", "name_taken", "name_too_long", "refused"];

/** The line on the page: the tool's name and that it is listed, or why it is not. */
export function McpToolLine({ mcp }: { mcp: McpTool | null }) {
  const { t } = useT();
  if (!mcp) return null;
  const reason = REASONS.includes(mcp.reason) ? mcp.reason : "refused";
  return (
    <div
      role="group"
      aria-label={t("mcptool.label")}
      className="flex max-w-3xl items-start gap-2.5 rounded-card border border-line bg-surface px-3.5 py-3 text-[0.82rem] text-ink-2"
    >
      <span className={`mt-0.5 ${mcp.listed ? "text-ink" : "text-state-failed"}`}>
        <Icon name={mcp.listed ? "plug" : "triangle-alert"} className="h-4 w-4" />
      </span>
      <span className="min-w-0">
        <span className="text-ink">{t("mcptool.label")}</span> <code className="font-mono text-[12px] break-all text-ink">{mcp.tool}</code>
        <span className="block">
          {mcp.listed ? t("mcptool.listed", { group: mcp.group }) : `${t("mcptool.unlisted")} ${t(`mcptool.reason.${reason}`, { group: mcp.group })}`}
        </span>
        {!mcp.listed && mcp.detail !== "" && <code className="mt-1 block font-mono text-[12px] break-words text-muted">{mcp.detail}</code>}
      </span>
    </div>
  );
}
