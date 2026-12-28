// A searchable list of the domains under DNS > Domains with an empty choice
// (contract v50: a settings key with ref "dns_domain" is never a text
// input). One component for the Nameservers page and the settings console,
// so the two places cannot drift apart. The value is the domain's ID.

import { useEffect, useMemo, useState } from "react";
import { Combobox } from "../components/Combobox";
import { dnsApi } from "./api";
import { domainOptions } from "./model";
import type { DnsDomain } from "./types";

export interface DomainList {
  domains: DnsDomain[];
  /** false until the first answer (or failure). */
  loaded: boolean;
  /** Why the list could not be read ("" = it could). */
  error: string;
}

/** Every DNS domain; given is used as is when the caller already has the list. */
export function useDnsDomains(given?: DnsDomain[]): DomainList {
  const [own, setOwn] = useState<DomainList>({ domains: [], loaded: false, error: "" });
  const skip = given !== undefined;
  useEffect(() => {
    if (skip) return;
    const ctl = new AbortController();
    dnsApi.domains(ctl.signal).then(
      (domains) => !ctl.signal.aborted && setOwn({ domains, loaded: true, error: "" }),
      (e: unknown) => !ctl.signal.aborted && setOwn({ domains: [], loaded: true, error: e instanceof Error ? e.message : String(e) }),
    );
    return () => ctl.abort();
  }, [skip]);
  return useMemo(() => (given !== undefined ? { domains: given, loaded: true, error: "" } : own), [given, own]);
}

/** Names of the domains by ID (settings review and history show names, never IDs). */
export function domainNames(domains: readonly DnsDomain[]): Record<string, string> {
  return Object.fromEntries(domains.map((d) => [d.id, d.display_name || d.name]));
}

export function DomainPick({
  id,
  value,
  onChange,
  list,
  none = "None",
  disabled,
  describedBy,
  invalid,
}: {
  id?: string;
  /** Domain ID, "" for none. */
  value: string;
  onChange: (id: string) => void;
  list: DomainList;
  /** Label of the empty choice. */
  none?: string;
  disabled?: boolean;
  describedBy?: string;
  invalid?: boolean;
}) {
  const options = useMemo(() => domainOptions(list.domains, value, list.loaded, none), [list.domains, list.loaded, value, none]);
  return (
    <>
      <Combobox id={id} value={value} options={options} onChange={onChange} placeholder="Search domains…" disabled={disabled} describedBy={describedBy} invalid={invalid} />
      {list.error ? (
        <p className="field-error" role="alert">
          The domains could not be loaded: {list.error}
        </p>
      ) : list.loaded && list.domains.length === 0 ? (
        <p className="field-hint">No domains yet. Add one under DNS first.</p>
      ) : null}
    </>
  );
}
