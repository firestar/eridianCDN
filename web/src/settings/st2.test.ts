import { describe, expect, it } from "vitest";
import { draftOf, fmtValue, parseText, problemKey, problemPrefix, reauthKeys, toText, type SettingKey } from "./api";

const k = (key: string, type: SettingKey["type"], extra: Partial<SettingKey> = {}): SettingKey => ({
  key,
  section: key.split(".")[0] ?? key,
  scope: "cluster",
  title: key,
  type,
  default: type === "object_list" || type === "string_list" ? [] : "",
  applies_to: "controller",
  ...extra,
});

const targets = k("remote.targets", "object_list", { reauth: true, fields: [{ name: "name", title: "Name", type: "string", required: true }] });
const keys = k("remote.trusted_keys", "string_list", { reauth: true });
const timeout = k("cloud.enroll_timeout", "duration", { default: "30m" });
const pem = k("smtp.ca_pem", "text", { format: "pem" });

describe("ST2 setting types", () => {
  it("round-trips string lists and object lists", () => {
    expect(toText(keys, ["ed25519:a", "ed25519:b"])).toBe("ed25519:a\ned25519:b");
    expect(parseText(keys, "ed25519:a\n\n ed25519:b \n")).toEqual(["ed25519:a", "ed25519:b"]);
    const d = draftOf([targets], { "remote.targets": [{ name: "sfo-07" }] });
    expect(parseText(targets, d["remote.targets"]?.text ?? "")).toEqual([{ name: "sfo-07" }]);
    expect(parseText(targets, "{")).toEqual({ error: "Not a valid list." });
    expect(toText(targets, undefined)).toBe("[]");
  });

  it("checks durations locally and keeps PEM text", () => {
    expect(parseText(timeout, "45m")).toBe("45m");
    expect(parseText(timeout, "1h30m")).toBe("1h30m");
    expect(parseText(timeout, "soon")).toEqual({ error: "Enter a duration such as 30m, 1h or 45s." });
    expect(parseText(pem, "a\r\nb\n")).toBe("a\nb");
  });

  it("maps nested problems to their key and entry", () => {
    expect(problemKey("values.remote.targets[2].host_key")).toBe("remote.targets");
    expect(problemKey("values.mcp.allowed_origins[0]")).toBe("mcp.allowed_origins");
    expect(problemPrefix("values.remote.targets[2].host_key")).toBe("Entry 3, host_key: ");
    expect(problemPrefix("values.smtp.host")).toBe("");
  });

  it("lists trust changes that need a password", () => {
    expect(reauthKeys([targets, keys, timeout], [{ key: "cloud.enroll_timeout" }, { key: "remote.trusted_keys" }]).map((x) => x.key)).toEqual(["remote.trusted_keys"]);
  });

  it("formats values for review", () => {
    expect(fmtValue(targets, [{ name: "a" }, { name: "b" }])).toBe("2 entries");
    expect(fmtValue(timeout, "")).toBe("not set");
    expect(fmtValue(pem, "-----BEGIN CERTIFICATE-----\nx\n-----END CERTIFICATE-----\n")).toBe("1 PEM block(s)");
  });
});
