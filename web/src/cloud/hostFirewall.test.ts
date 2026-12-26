import { describe, expect, it } from "vitest";
import { hostFirewallText } from "./model";

// B9: what the install opened in a cloud server's own firewall.
describe("hostFirewallText", () => {
  it("names the firewalls opened, port 53 included", () => {
    expect(hostFirewallText("ufw")).toContain("ufw: control, role ports and UDP/TCP 53 opened");
    expect(hostFirewallText("ufw firewalld")).toMatch(/^ufw and firewalld: /);
  });
  it("says when nothing was active or Windows", () => {
    expect(hostFirewallText("none")).toBe("None active; nothing changed");
    expect(hostFirewallText("windows")).toContain("Windows Firewall");
  });
});
