// Zone and certificate forms pick a DNS provider. A hosted domain joins
// that list through the provider kind "eridian" (contract v48 section 11,
// card D4): one provider "Eridian nameservers" whose zones are hosted
// domains. This switch adds or removes the domain there. It shows only when
// the controller offers the kind (D4 turns it on).

import { useEffect, useState } from "react";
import { acmeDns, type DnsProvider, type DnsProviderKind } from "../delivery/acmeDns";
import { Note } from "./parts";
import type { DnsDomain } from "./types";

const KIND = "eridian" as DnsProviderKind;
// Provider names are identifiers: a letter, then letters, digits, '_' or '-'.
export const ERIDIAN_PROVIDER_NAME = "eridian-nameservers";

/** The eridian provider holding hosted domains, or null; undefined while the kind is not offered. */
export function useEridianProvider(): { available: boolean; provider: DnsProvider | null; reload: () => void } {
  const [state, setState] = useState<{ available: boolean; provider: DnsProvider | null }>({ available: false, provider: null });
  const [nonce, setNonce] = useState(0);
  useEffect(() => {
    const ctl = new AbortController();
    Promise.all([acmeDns.kinds(ctl.signal), acmeDns.providers(ctl.signal)]).then(
      ([k, ps]) => {
        if (ctl.signal.aborted) return;
        const available = k.kinds.some((x) => x.kind === KIND);
        setState({ available, provider: ps.find((p) => p.kind === KIND) ?? null });
      },
      () => undefined,
    );
    return () => ctl.abort();
  }, [nonce]);
  return { ...state, reload: () => setNonce((n) => n + 1) };
}

export function UseForZones({ domain, canEdit }: { domain: DnsDomain; canEdit: boolean }) {
  const { available, provider, reload } = useEridianProvider();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  if (!available || domain.backend !== "eridian") return null;
  const on = !!provider?.zones.includes(domain.name);
  const toggle = async () => {
    setBusy(true);
    setError("");
    try {
      const zones = on ? (provider?.zones ?? []).filter((z) => z !== domain.name) : [...(provider?.zones ?? []), domain.name];
      const req = { name: provider?.name ?? ERIDIAN_PROVIDER_NAME, kind: KIND, auth_ref: "", zones, settings: {} };
      if (provider) await acmeDns.update(provider, req);
      else await acmeDns.create(req);
      reload();
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <div className="field">
      <label className="check">
        <input type="checkbox" checked={on} disabled={!canEdit || busy} onChange={toggle} /> Zones and certificates can use {domain.name}
      </label>
      <p className="field-hint">
        Adds it to the DNS provider “{provider?.name ?? ERIDIAN_PROVIDER_NAME}”, listed next to your other providers in the zone and certificate forms. Zones then
        keep their address records here and certificates prove ownership here.
      </p>
      {error ? <Note tone="bad">{error}</Note> : null}
    </div>
  );
}
