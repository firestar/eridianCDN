// Records whether the last input was the keyboard or a pointer, as
// <html data-input="keyboard|pointer">. ui.css uses it for one thing: an
// element that receives focus from script (a page heading after navigation,
// tabindex="-1") shows its focus ring only when the user is on the keyboard.
// Browsers disagree on :focus-visible for script focus after a click.

let installed = false;

export function installFocusModality(doc: Document | undefined = typeof document === "undefined" ? undefined : document): void {
  if (!doc || installed) return;
  installed = true;
  const set = (v: "keyboard" | "pointer") => {
    if (doc.documentElement.dataset.input !== v) doc.documentElement.dataset.input = v;
  };
  doc.addEventListener(
    "keydown",
    (e) => {
      // Modifier chords (Ctrl+K) and bare modifiers do not mean "navigating by keyboard".
      if (e.metaKey || e.ctrlKey || e.altKey || ["Shift", "Control", "Alt", "Meta"].includes(e.key)) return;
      set("keyboard");
    },
    true,
  );
  doc.addEventListener("pointerdown", () => set("pointer"), true);
}
