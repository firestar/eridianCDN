# PD1 evidence: private controller, controller-dialed control stream

2026-12-20, linux/amd64, build of the working tree (not deployed).

Real processes (`.fixture/pd1`, git-ignored): controller with only
`controller.listen` 127.0.0.1:17400 (**no node listener**); node (agent role)
with `control_listener` 127.0.0.1:17405 + CA pin and **no controller_url**.

- Console Add server → "Controller dials the server": dialed 127.0.0.1:17405,
  the node enrolled over the controller's connection (`desktop-enroll-by-dial.png`,
  `mobile-enroll-by-dial.png`).
- Approved by fingerprint in the console; certificate issued and control stream
  online and in sync over controller-opened connections ("Server → controller:
  No connection from the server"; "Controller → server: 2 open")
  (`desktop-node-reachability.png`, `mobile-node-reachability.png`).
- Explicit public peer address set via the Reachability editor (review dialog
  `desktop-review-dialog.png`); the address in use changed from the configured
  127.0.0.1:17401 to 203.0.113.9:7401 on the next heartbeat.
- Controller restarted twice; node log: "controller restarted; control stream
  resumed" both times.

Automated: `go test ./internal/roles/controller -run TestPrivateControllerEndToEnd`
(enroll, approve, settings apply, staged rollout, purge, node action, controller
restart, node restart; no node listener exists), `./internal/reach`
(handshake, refusals, pool), `./internal/control -run ApplyReach`.
