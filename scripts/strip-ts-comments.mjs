import fs from "node:fs";
import ts from "typescript";

const keep = /^(\/\/\/\s*<reference|\/\/\s*@ts-|\/\/\s*eslint|\/\*\s*eslint|\/\/\s*biome-ignore|\/\*\*?\s*@(license|preserve))/;

for (const path of process.argv.slice(2)) {
  const text = fs.readFileSync(path, "utf8");
  const kind = path.endsWith(".tsx") ? ts.ScriptKind.TSX : ts.ScriptKind.TS;
  const sf = ts.createSourceFile(path, text, ts.ScriptTarget.Latest, true, kind);
  const ranges = new Map();

  const addRanges = (list) => {
    for (const r of list ?? []) ranges.set(r.pos, r);
  };
  const visit = (node) => {
    addRanges(ts.getLeadingCommentRanges(text, node.getFullStart()));
    addRanges(ts.getTrailingCommentRanges(text, node.getEnd()));
    for (const child of node.getChildren(sf)) visit(child);
  };
  visit(sf);
  addRanges(ts.getTrailingCommentRanges(text, sf.endOfFileToken.getFullStart()));

  const empties = [];
  const findEmptyJsx = (node) => {
    if (ts.isJsxExpression(node) && !node.expression) {
      empties.push({ pos: node.getStart(sf), end: node.getEnd() });
    }
    ts.forEachChild(node, findEmptyJsx);
  };
  findEmptyJsx(sf);

  const spans = [];
  for (const r of ranges.values()) {
    if (keep.test(text.slice(r.pos, r.end))) continue;
    spans.push({ pos: r.pos, end: r.end });
  }
  for (const e of empties) {
    const inside = spans.some((s) => s.pos > e.pos && s.end < e.end);
    if (inside) spans.push(e);
  }
  const merged = [];
  for (const s of spans.sort((a, b) => a.pos - b.pos)) {
    const last = merged[merged.length - 1];
    if (last && s.pos <= last.end) last.end = Math.max(last.end, s.end);
    else merged.push({ ...s });
  }

  let out = text;
  for (const s of merged.reverse()) {
    let before = out.slice(0, s.pos);
    let after = out.slice(s.end);
    const lineStart = before.lastIndexOf("\n") + 1;
    const nl = after.indexOf("\n");
    const rest = nl >= 0 ? after.slice(0, nl) : after;
    if (before.slice(lineStart).trim() === "" && rest.trim() === "") {
      before = before.slice(0, lineStart);
      after = nl >= 0 ? after.slice(nl + 1) : "";
    } else {
      before = before.replace(/[ \t]+$/, "");
      if (before.slice(lineStart).trim() !== "" && rest.trim() !== "" && !/^[\s,;)\]}.]/.test(after)) {
        before += " ";
      }
    }
    out = before + after;
  }
  out = out.replace(/\n{3,}/g, "\n\n");
  if (out !== text) fs.writeFileSync(path, out);
}
