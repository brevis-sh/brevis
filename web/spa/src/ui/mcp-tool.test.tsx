import { screen } from "@testing-library/react";
import { describe, expect, it } from "vitest";
import { renderApp } from "../test/harness";
import { McpToolLine } from "./mcp-tool";

// The harness has an empty catalog: a word shows as its [key].
const base = { tool: "endpoint_crm_find_customer", group: "endpoints", listed: true, reason: "", detail: "" };
const line = () => screen.getByRole("group", { name: "[mcptool.label]" }).textContent ?? "";

describe("McpToolLine", () => {
  it("draws nothing for what did not ask to be a tool", () => {
    const { container } = renderApp(<McpToolLine mcp={null} />);
    expect(container.querySelector("[role=group]")).toBeNull();
  });

  it("names a listed tool and says it is listed", () => {
    renderApp(<McpToolLine mcp={base} />);
    expect(line()).toContain("endpoint_crm_find_customer");
    expect(line()).toContain("[mcptool.listed]");
    expect(line()).not.toContain("[mcptool.unlisted]");
  });

  it("says why a tool that asked is not listed, with the engine's words for a refusal", () => {
    renderApp(<McpToolLine mcp={{ ...base, listed: false, reason: "refused", detail: "route: {id} is not an argument" }} />);
    expect(line()).toContain("[mcptool.unlisted] [mcptool.reason.refused]");
    expect(line()).toContain("route: {id} is not an argument");
    expect(line()).not.toContain("[mcptool.listed]");
  });

  it("says each reason by its own message", () => {
    renderApp(<McpToolLine mcp={{ ...base, listed: false, reason: "group_off" }} />);
    expect(line()).toContain("[mcptool.reason.group_off]");
  });

  it("says an endpoint that reads its key's tenant has no tenant named for the engine", () => {
    renderApp(<McpToolLine mcp={{ ...base, listed: false, reason: "tenant_unset" }} />);
    expect(line()).toContain("[mcptool.reason.tenant_unset]");
  });

  it("reads a reason this console does not know as a refusal, not as a missing message", () => {
    renderApp(<McpToolLine mcp={{ ...base, listed: false, reason: "something_new" }} />);
    expect(line()).toContain("[mcptool.reason.refused]");
    expect(line()).not.toContain("something_new");
  });
});
