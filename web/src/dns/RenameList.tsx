// What a change of the nameserver domain, or a name typed on a server that
// another one has automatically, does to the other nameservers, as the
// controller listed it when it refused the save (contract v50, 22.1, 22.2):
// every rename, the domains that would lose all their nameservers, and the
// registrars to update. The names are the ones the servers really get. Shown
// before the user confirms, on DNS > Nameservers and in the settings review
// and rollback.

import { orphanedWarning, registrarNote, type NameserverRenames } from "../settings/api";
import "./dns.css";

export function NameserverRenameList({
  info,
  records = "Address records Eridian made for the old names are removed. Records that were already there and matched stay as they are.",
}: {
  info: NameserverRenames;
  /** What happens to the address records. */
  records?: string;
}) {
  const more = info.count - info.servers.length;
  const orphaned = orphanedWarning(info);
  const registrar = registrarNote(info);
  return (
    <>
      {info.servers.length ? (
        <ul className="dns-renames">
          {info.servers.map((s) => (
            <li key={s.node_id || s.from}>
              <span className="mono">{s.from}</span> {s.to ? "becomes" : "loses its name"} {s.to ? <span className="mono">{s.to}</span> : null}{" "}
              {s.node_name ? <span className="dns-renames-server">({s.node_name})</span> : null}
            </li>
          ))}
          {more > 0 ? <li>and {more.toLocaleString()} more</li> : null}
        </ul>
      ) : null}
      {orphaned ? (
        <p className="dns-renames-orphaned">
          <strong>{orphaned}</strong>
        </p>
      ) : null}
      {registrar ? <p>{registrar}</p> : null}
      <p>{records}</p>
    </>
  );
}
