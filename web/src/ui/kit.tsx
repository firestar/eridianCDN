// Component kit page. Development only: served by `npm run dev` at
// /ui-kit.html. The production build starts from index.html and never
// reaches this file.

import { StrictMode, useRef, useState } from "react";
import { createRoot } from "react-dom/client";
import "../styles.css";
import {
  Card,
  ChoiceCard,
  ChoiceGroup,
  Dialog,
  EmptyState,
  EntryList,
  EntryRow,
  Meter,
  PageHeader,
  ProgressSegments,
  ReviewDialog,
  StatusBadge,
  Stepper,
  ToastProvider,
  useToast,
  WorldMap,
  type MapRoute,
  type MapSite,
} from "./index";

const steps = [
  { id: "method", label: "Method" },
  { id: "connect", label: "Connect" },
  { id: "configure", label: "Configure" },
  { id: "review", label: "Review" },
];

const sites: MapSite[] = [
  { id: "fra", label: "FRA", lat: 50.1, lon: 8.7, tone: "good", value: "1,204 req/s" },
  { id: "lhr", label: "LHR", lat: 51.5, lon: -0.5, tone: "good" },
  { id: "iad", label: "IAD", lat: 38.9, lon: -77.4, tone: "good", value: "980 req/s" },
  { id: "sjc", label: "SJC", lat: 37.4, lon: -121.9, tone: "warn" },
  { id: "gru", label: "GRU", lat: -23.4, lon: -46.5, tone: "good" },
  { id: "sin", label: "SIN", lat: 1.4, lon: 104, tone: "bad" },
  { id: "nrt", label: "NRT", lat: 35.8, lon: 140.4, tone: "good" },
  { id: "syd", label: "SYD", lat: -33.9, lon: 151.2, tone: "muted" },
  { id: "jnb", label: "JNB", lat: -26.1, lon: 28.2, tone: "good" },
  { id: "lab", label: "Lab rack" },
  { id: "new", label: "Unplaced", lat: null, lon: null },
];

const routes: MapRoute[] = [
  { from: "fra", to: "iad", weight: 0.9, animated: true },
  { from: "fra", to: "sin", weight: 0.5, tone: "warn", animated: true },
  { from: "iad", to: "sjc", weight: 0.4 },
  { from: "iad", to: "gru", weight: 0.3, animated: true },
  { from: "sin", to: "syd", weight: 0.2, tone: "muted" },
  { from: "nrt", to: "sjc", weight: 0.6, animated: true },
  { from: "fra", to: "jnb", weight: 0.3, tone: "good" },
];

function Kit() {
  const toast = useToast();
  const [step, setStep] = useState("configure");
  const [method, setMethod] = useState("ssh");
  const [site, setSite] = useState<string | undefined>("fra");
  const [dialog, setDialog] = useState(false);
  const [review, setReview] = useState<"" | "apply" | "danger">("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const heading = useRef<HTMLHeadingElement>(null);

  const confirm = () => {
    setBusy(true);
    setError("");
    setTimeout(() => {
      setBusy(false);
      if (review === "danger") {
        setError("The controller rejected the change: 2 servers are still draining.");
        return;
      }
      setReview("");
      toast({ tone: "good", title: "Rollout started", detail: "42 servers in 3 waves." });
    }, 900);
  };

  return (
    <main id="main" style={{ display: "grid", gap: 18, maxWidth: 1180, margin: "0 auto" }}>
      <PageHeader
        ref={heading}
        title="UI kit"
        summary="Shared components, development only."
        actions={
          <>
            {/* Same script focus a route change does: ring with the keyboard, none with the mouse. */}
            <button type="button" onClick={() => heading.current?.focus()}>
              Focus heading
            </button>
            <button type="button" onClick={() => toast({ tone: "good", title: "Saved", detail: "Zone eu-west updated." })}>
              Toast
            </button>
            <button type="button" onClick={() => toast({ tone: "bad", title: "Could not save", detail: "revision_mismatch: changed by someone else." })}>
              Error toast
            </button>
            <button type="button" onClick={() => setDialog(true)}>
              Dialog
            </button>
            <button type="button" onClick={() => setReview("danger")}>
              Danger review
            </button>
            <button type="button" className="primary" onClick={() => setReview("apply")}>
              Review
            </button>
          </>
        }
      />

      <Card title="Add server" meta="Stepper + ProgressSegments">
        <div style={{ display: "grid", gap: 16 }}>
          <Stepper steps={steps} current={step} onStep={setStep} label="Add server steps" />
          <ProgressSegments total={5} done={2} label="Setup progress" />
          <ChoiceGroup label="How should this server join?">
            <ChoiceCard eyebrow="Recommended" title="Install over SSH" description="The controller connects, installs the agent and enrolls the server." selected={method === "ssh"} onSelect={() => setMethod("ssh")} />
            <ChoiceCard title="Run a command" description="Copy a one-time command and run it on the server yourself." selected={method === "cmd"} onSelect={() => setMethod("cmd")} />
            <ChoiceCard title="Cloud provisioning" description="Connect a cloud account first." selected={method === "cloud"} onSelect={() => setMethod("cloud")} disabled />
            <ChoiceCard title="Offline bundle" description="Download a signed bundle for servers without outbound access." selected={method === "bundle"} onSelect={() => setMethod("bundle")} />
          </ChoiceGroup>
          <div className="actions">
            <button type="button" onClick={() => setStep(steps[Math.min(steps.length - 1, steps.findIndex((s) => s.id === step) + 1)]?.id ?? step)}>
              Continue
            </button>
          </div>
        </div>
      </Card>

      <Card title="Sites" meta={site ? `Selected: ${site}` : "None selected"}>
        <WorldMap sites={sites} routes={routes} selected={site} onSelect={setSite} />
      </Card>

      <div style={{ display: "grid", gap: 18, gridTemplateColumns: "repeat(auto-fit, minmax(300px, 1fr))" }}>
        <Card title="Usage" meta="Meter">
          <div style={{ display: "grid", gap: 14 }}>
            <Meter label="Requests this month" value={412_000_000} max={1_000_000_000} display="412M / 1B" />
            <Meter label="Transfer" value={870} max={1000} tone="warn" display="870 GB / 1 TB" />
            <Meter label="Disk" value={97} max={100} tone="bad" display="97%" />
            <Meter label="CPU" value={18} max={100} tone="good" display="18%" />
          </div>
        </Card>
        <Card title="Alerts" meta="EntryRow" flush>
          <EntryList label="Alerts">
            <EntryRow tone="bad" primary="SIN origin unreachable" secondary="3 servers · failing for 12 min" meta={<StatusBadge tone="bad">Critical</StatusBadge>} actions={<button type="button">Acknowledge</button>} />
            <EntryRow tone="warn" primary="Certificate expires in 6 days" secondary="cdn.example.com" meta="09:14 UTC" actions={<button type="button">Renew</button>} />
            <EntryRow tone="good" primary="Drain finished" secondary="fra-edge-12 is out of rotation" meta="08:51 UTC" />
          </EntryList>
        </Card>
        <Card title="Rules" meta="EmptyState">
          <EmptyState
            title="No automation rules yet"
            action={
              <button type="button" className="primary">
                New rule
              </button>
            }
          >
            <p>Rules drain, restart or replace servers when a condition holds.</p>
          </EmptyState>
        </Card>
      </div>

      <Dialog
        open={dialog}
        title="Rename site"
        onClose={() => setDialog(false)}
        footer={
          <>
            <button type="button" onClick={() => setDialog(false)}>
              Cancel
            </button>
            <button type="button" className="primary" onClick={() => setDialog(false)}>
              Save
            </button>
          </>
        }
      >
        <div className="field">
          <label htmlFor="kit-name">Site name</label>
          <input id="kit-name" defaultValue="Frankfurt" />
        </div>
        <div className="field">
          <label htmlFor="kit-code">Code</label>
          <input id="kit-code" defaultValue="FRA" />
        </div>
      </Dialog>

      <ReviewDialog
        open={review !== ""}
        title={review === "danger" ? "Remove 2 servers" : "Review rollout"}
        changes={
          review === "danger"
            ? [
                { label: "fra-edge-12", before: "Drained", after: "Removed" },
                { label: "fra-edge-13", before: "Drained", after: "Removed" },
              ]
            : [
                { label: "Agent version", before: "1.4.2", after: "1.5.0" },
                { label: "Wave size", before: "10%", after: "25%" },
                { label: "Pause between waves", after: "5 min" },
              ]
        }
        impact={review === "danger" ? <p>Enrollment certificates are revoked. This cannot be undone.</p> : <p>42 servers restart their agent in 3 waves. Traffic stays on the other servers of each site.</p>}
        confirmLabel={review === "danger" ? "Remove servers" : "Start rollout"}
        danger={review === "danger"}
        busy={busy}
        error={error || undefined}
        onConfirm={confirm}
        onClose={() => {
          setReview("");
          setError("");
        }}
      />
    </main>
  );
}

const root = document.getElementById("root");
if (root) {
  createRoot(root).render(
    <StrictMode>
      <ToastProvider>
        <Kit />
      </ToastProvider>
    </StrictMode>,
  );
}
