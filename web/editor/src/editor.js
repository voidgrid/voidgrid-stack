// The editor on a stack's file page. It replaces the plain textarea when the
// script loads and works; without it the textarea saves as before. Problems come
// from two places: the YAML parser as you type, and compose itself, asked through
// the same preview the Review button uses, a moment after you stop typing.
import { basicSetup, EditorView } from "codemirror";
import { EditorState } from "@codemirror/state";
import { yaml } from "@codemirror/lang-yaml";
import { HighlightStyle, syntaxHighlighting, syntaxTree } from "@codemirror/language";
import { linter, lintGutter, openLintPanel } from "@codemirror/lint";
import { tags as t } from "@lezer/highlight";

const form = document.getElementById("editor");
const area = form && form.querySelector("textarea.editor");

// CodeMirror adds its styles as a <style> element; the page's policy allows it with this nonce.
const nonceMeta = document.querySelector('meta[name="csp-nonce"]');
const nonce = nonceMeta ? nonceMeta.content : "";

function field(name) {
  const el = form.querySelector('input[name="' + name + '"]');
  return el ? el.value : "";
}

// The terminal palette of terminal.css, so the editor does not look borrowed.
const theme = EditorView.theme(
  {
    "&": { backgroundColor: "var(--bg)", color: "var(--fg)", border: "1px solid var(--line)", borderRadius: "var(--radius)", maxHeight: "75vh" },
    "&.cm-focused": { outline: "2px solid var(--accent)", outlineOffset: "1px" },
    ".cm-scroller": { fontFamily: "var(--font)", lineHeight: "1.5", minHeight: "24em" },
    ".cm-content": { caretColor: "var(--accent)" },
    ".cm-cursor": { borderLeftColor: "var(--accent)" },
    ".cm-gutters": { backgroundColor: "var(--card)", color: "var(--muted)", borderRight: "1px solid var(--line)" },
    ".cm-activeLine, .cm-activeLineGutter": { backgroundColor: "rgba(51, 255, 102, 0.07)" },
    "&.cm-focused .cm-selectionBackground, .cm-selectionBackground, .cm-content ::selection": { backgroundColor: "rgba(0, 255, 102, 0.28)" },
    ".cm-panels": { backgroundColor: "var(--card)", color: "var(--fg)", borderColor: "var(--line)" },
    ".cm-panels input, .cm-panels button": { font: "inherit", backgroundColor: "var(--bg)", color: "var(--fg)", border: "1px solid var(--line)" },
    ".cm-tooltip": { backgroundColor: "var(--card)", border: "1px solid var(--line)", color: "var(--fg)" },
    ".cm-panel.cm-panel-lint ul [aria-selected]": { backgroundColor: "var(--line)", color: "var(--fg)" },
    ".cm-diagnostic-error": { borderLeftColor: "var(--bad)" },
    ".cm-diagnostic-warning": { borderLeftColor: "var(--warn)" },
    ".cm-lintRange-error": { backgroundImage: "none", textDecoration: "underline wavy var(--bad)" },
  },
  { dark: true },
);

const highlight = HighlightStyle.define([
  { tag: [t.propertyName, t.definition(t.propertyName)], color: "var(--accent)" },
  { tag: [t.string, t.content], color: "var(--fg)" },
  { tag: [t.number, t.bool, t.null, t.atom], color: "var(--warn)" },
  { tag: [t.comment, t.lineComment], color: "var(--muted)", fontStyle: "italic" },
  { tag: [t.keyword, t.operator, t.meta, t.labelName], color: "#66ccff" },
  { tag: [t.separator, t.punctuation, t.brace, t.squareBracket], color: "var(--muted)" },
]);

// Syntax errors the parser finds, at once.
const syntax = linter((view) => {
  const found = [];
  syntaxTree(view.state).iterate({
    enter(node) {
      if (node.type.isError) {
        found.push({ from: node.from, to: Math.max(node.to, Math.min(node.from + 1, view.state.doc.length)), severity: "error", message: "YAML does not parse here" });
      }
    },
  });
  return found.slice(0, 50);
});

// What compose says of the files with this change. It reads the whole stack, so
// it is slower and asked less often.
let asked = 0;
const compose = linter(
  async (view) => {
    const mine = ++asked;
    const doc = view.state.doc;
    let res;
    try {
      res = await fetch("/api/v1/stack-file/preview", {
        method: "POST",
        credentials: "same-origin",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify({ host: field("host"), project: field("project"), dir: field("dir"), file: field("file"), content: doc.toString() }),
      });
    } catch {
      return [];
    }
    if (!res.ok || mine !== asked) return [];
    const data = await res.json();
    if (!data.error) return [];
    const m = /line (\d+)/.exec(data.error);
    const line = doc.line(Math.min(Math.max(m ? Number(m[1]) : 1, 1), doc.lines));
    return [{ from: line.from, to: Math.max(line.to, line.from), severity: "error", message: "compose: " + data.error }];
  },
  { delay: 900 },
);

if (area) {
  try {
    const host = document.createElement("div");
    host.className = "editor-host";
    area.after(host);
    const view = new EditorView({
      parent: host,
      state: EditorState.create({
        doc: area.value,
        extensions: [EditorView.cspNonce.of(nonce), basicSetup, yaml(), syntaxHighlighting(highlight), theme, lintGutter(), syntax, compose, EditorView.contentAttributes.of({ "aria-label": area.getAttribute("aria-label") || "file" })],
      }),
    });
    area.hidden = true;
    // The form posts the textarea: hand it what is in the editor.
    form.addEventListener("submit", () => {
      area.value = view.state.doc.toString();
    });
    openLintPanel(view);
  } catch (err) {
    // Leave the plain textarea in place.
    area.hidden = false;
    console.error("editor", err);
  }
}
