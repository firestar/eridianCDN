import { describe, expect, it } from "vitest";
import { enrolledHow } from "./NodeDetail";

// Card PD6: a controller-dialed server (remote site or cloud) also has an
// invitation (the controller delivers it over the connection it opens),
// so the node record decides the direction, not the invitation list.
describe("enrolledHow", () => {
  it("prefers the node record over the invitation heuristic", () => {
    expect(enrolledHow("outgoing", { how: "incoming" })).toBe("by Eridian over the server's control listener (outgoing)");
    expect(enrolledHow("cloud", null)).toBe("by Eridian after cloud provisioning (outgoing)");
    expect(enrolledHow("incoming", null)).toBe("with an invitation (incoming)");
  });
  it("names the transport of a remote-enrollment job", () => {
    expect(enrolledHow("outgoing", { how: "outgoing", transport: "ssh" })).toBe("by Eridian over SSH (outgoing)");
  });
  it("falls back to the invitation for older records", () => {
    expect(enrolledHow(undefined, { how: "incoming" })).toBe("with an invitation (incoming)");
    expect(enrolledHow(undefined, null)).toBe("");
  });
});
