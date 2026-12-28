// What a change of the nameserver domain does to the nameservers, as the
// controller listed it when it refused the save (contract v50, 22.1):
// every rename, the domains that would lose all their nameservers, and the
// registrars to update. Shown before the user confirms, on DNS > Nameservers
// and in the settings review and rollback.

import { orphanedWarning, registrarNote, type NameserverRenames } from "../settings/api";
import { nameTakenBy } from "./model";
import type { DnsNameserver } from "./types";
import "./dns.css";

export function NameserverRenameList({
  info,
  servers,
}: {
  info: NameserverRenames;
  /** The nameserver list, when the page has it: a new name that another server has typed by hand is pointed out. */
  servers?: readonly DnsNameserver[];
}) {
  const more = info.count - info.servers.length;
  const orphaned = orphanedWarning(info);
  const registrar = registrarNote(info);
  return (
    <>
      {info.servers.length ? (
        <ul className="dns-renames">
          {info.servers.map((s) => {
            const taken = servers ? nameTakenBy(s.to, s.node_id, servers) : "";
            return (
              <li key={s.node_id || s.from}>
                <span className="mono">{s.from}</span> {s.to ? "becomes" : "loses its name"} {s.to ? <span className="mono">{s.to}</span> : null}{" "}
                {s.node_name ? <span className="dns-renames-server">({s.node_name})</span> : null}
                {taken ? (
                  <strong className="dns-renames-taken">
                    {taken} already has this name, typed by hand. Two servers cannot share a name: give {taken} another name first, or its address records stop being
                    kept.
                  </strong>
                ) : null}
              </li>
            );
          })}
          {more > 0 ? <li>and {more.toLocaleString()} more</li> : null}
        </ul>
      ) : null}
      {orphaned ? (
        <p className="dns-renames-orphaned">
          <strong>{orphaned}</strong>
        </p>
      ) : null}
      {registrar ? <p>{registrar}</p> : null}
      <p>Address records Eridian made for the old names are removed. Records that were already there and matched stay as they are.</p>
    </>
  );
}
