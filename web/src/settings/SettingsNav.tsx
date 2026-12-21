// Settings sections nested under "Settings" in the main rail (A2 redesign).
// Shown only on /settings pages; badges come from navState.

import { linkHandler } from "../router";
import { navGroupsOf, sectionOfPath, sectionPath } from "./layout";
import { useSettingsNav } from "./navState";

export function SettingsNav({ path, onNavigate }: { path: string; onNavigate: () => void }) {
  const st = useSettingsNav();
  const current = sectionOfPath(path);
  const groups = navGroupsOf(st.sections);
  return (
    <div className="rail-sub" aria-label="Settings sections" role="group">
      {groups.map((g) => (
        <div key={g.id}>
          <p className="rail-sub-head" id={`set-nav-${g.id}`}>
            {g.title}
          </p>
          <ul aria-labelledby={`set-nav-${g.id}`}>
            {g.sections.map((x) => {
              const unsaved = st.unsaved[x.id] ?? 0;
              const off = st.off.includes(x.id);
              const pending = x.id === "delivery" ? st.pending : 0;
              return (
                <li key={x.id}>
                  <a href={sectionPath(x.id)} aria-current={current === x.id ? "page" : undefined} onClick={linkHandler(sectionPath(x.id), onNavigate)}>
                    <span>{x.title}</span>
                    {unsaved ? (
                      <span className="rail-badge rail-badge-warn" title={`${unsaved} unsaved`}>
                        {unsaved}
                        <span className="visually-hidden"> unsaved</span>
                      </span>
                    ) : off ? (
                      <span className="rail-badge">Off</span>
                    ) : pending ? (
                      <span className="rail-badge rail-badge-accent" title={`${pending} servers not on the current revision`}>
                        {pending}
                        <span className="visually-hidden"> pending</span>
                      </span>
                    ) : null}
                  </a>
                </li>
              );
            })}
          </ul>
        </div>
      ))}
    </div>
  );
}
