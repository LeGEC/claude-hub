"use strict";
// A small Markdown renderer for Claude's replies. It builds DOM nodes and
// never parses HTML: the text is untrusted, and HTML in it shows as text.
// Links open only for http, https and mailto URLs; images are not loaded
// (they show as a link).
//
// Blocks: paragraphs (a newline is a line break), ATX headings, fenced code,
// block quotes, ordered and unordered lists (nested by indentation), GFM
// tables, thematic breaks. Inline: code spans, **strong**, *em*, _em_,
// ~~del~~, [links](url), <autolinks>, bare URLs, backslash escapes.

const MD_FENCE = /^ {0,3}(`{3,}|~{3,})\s*([^`\s]*)[^`]*$/;
const MD_HEADING = /^ {0,3}(#{1,6})(?:\s+(.*?))?(?:\s+#+)?\s*$/;
const MD_HR = /^ {0,3}([-*_])(?:\s*\1){2,}\s*$/;
const MD_QUOTE = /^ {0,3}> ?/;
const MD_ITEM = /^(\s*)([-*+]|\d{1,9}[.)])(\s+|$)/;
const MD_TABLE_SEP = /^\s*\|?\s*:?-+:?\s*(\|\s*:?-+:?\s*)*\|?\s*$/;

function mdEl(tag, children) {
  const e = document.createElement(tag);
  for (const c of children || []) e.append(c);
  return e;
}

function renderMarkdown(text) {
  const frag = document.createDocumentFragment();
  for (const b of mdBlocks(text.replace(/\r\n?/g, "\n").split("\n"))) frag.append(b);
  return frag;
}

const indentOf = (line) => line.match(/^\s*/)[0].replace(/\t/g, "    ").length;
const isTableStart = (lines, i) => i + 1 < lines.length && lines[i].includes("|") && MD_TABLE_SEP.test(lines[i + 1]);

// A line that starts a block other than a paragraph.
function mdStartsBlock(lines, i) {
  const l = lines[i];
  return MD_FENCE.test(l) || MD_HEADING.test(l) || MD_HR.test(l) || MD_QUOTE.test(l) || MD_ITEM.test(l) || isTableStart(lines, i);
}

function mdBlocks(lines) {
  const out = [];
  let i = 0;
  while (i < lines.length) {
    const line = lines[i];
    let m;
    if (!line.trim()) {
      i++;
    } else if ((m = MD_FENCE.exec(line))) {
      const fence = m[1];
      const body = [];
      for (i++; i < lines.length && !new RegExp(`^ {0,3}${fence[0]}{${fence.length},}\\s*$`).test(lines[i]); i++) body.push(lines[i]);
      i++; // the closing fence (or the end)
      const code = mdEl("code", [body.join("\n")]);
      if (m[2]) code.dataset.lang = m[2];
      out.push(mdEl("pre", [code]));
    } else if ((m = MD_HEADING.exec(line))) {
      out.push(mdEl(`h${m[1].length}`, mdInline(m[2] || "")));
      i++;
    } else if (MD_HR.test(line)) {
      out.push(mdEl("hr"));
      i++;
    } else if (MD_QUOTE.test(line)) {
      const body = [];
      for (; i < lines.length && lines[i].trim() && (MD_QUOTE.test(lines[i]) || !mdStartsBlock(lines, i)); i++) {
        body.push(lines[i].replace(MD_QUOTE, ""));
      }
      out.push(mdEl("blockquote", mdBlocks(body)));
    } else if (MD_ITEM.test(line)) {
      i = mdList(lines, i, out);
    } else if (isTableStart(lines, i)) {
      i = mdTable(lines, i, out);
    } else {
      const para = [];
      for (; i < lines.length && lines[i].trim() && (para.length === 0 || !mdStartsBlock(lines, i)); i++) para.push(lines[i].trim());
      const children = [];
      para.forEach((l, k) => {
        if (k > 0) children.push(mdEl("br"));
        children.push(...mdInline(l));
      });
      out.push(mdEl("p", children));
    }
  }
  return out;
}

// A list: the items at the indentation of the first one. The lines indented
// further belong to the current item (nested blocks, continuation).
function mdList(lines, i, out) {
  const first = MD_ITEM.exec(lines[i]);
  const base = indentOf(lines[i]);
  const ordered = /\d/.test(first[2]);
  const list = mdEl(ordered ? "ol" : "ul");
  if (ordered && parseInt(first[2], 10) !== 1) list.start = parseInt(first[2], 10);
  const items = [];
  let item = null;
  let loose = false;
  while (i < lines.length) {
    const line = lines[i];
    const m = MD_ITEM.exec(line);
    if (m && indentOf(line) === base && /\d/.test(m[2]) === ordered) {
      item = { body: [line.slice(m[0].length)], indent: m[0].length };
      items.push(item);
      i++;
    } else if (!line.trim()) {
      // A blank line: the list goes on if the next line is indented or is an item.
      let j = i + 1;
      while (j < lines.length && !lines[j].trim()) j++;
      const next = lines[j];
      const nm = next !== undefined && MD_ITEM.exec(next);
      if (next === undefined || !(indentOf(next) > base || (nm && indentOf(next) === base))) break;
      if (indentOf(next) <= base) loose = true;
      item.body.push("");
      i++;
    } else if (indentOf(line) > base) {
      item.body.push(line.replace(new RegExp(`^\\s{0,${item.indent}}`), ""));
      i++;
    } else if (!mdStartsBlock(lines, i) && item.body[item.body.length - 1].trim()) {
      item.body.push(line); // a lazy continuation of the paragraph
      i++;
    } else {
      break;
    }
  }
  for (const it of items) {
    const blocks = mdBlocks(it.body);
    // A tight list: the text of an item is not in a paragraph.
    const children = loose ? blocks : blocks.flatMap((b) => (b.tagName === "P" ? [...b.childNodes] : [b]));
    list.append(mdEl("li", children));
  }
  out.push(list);
  return i;
}

function mdCells(line) {
  let s = line.trim();
  if (s.startsWith("|")) s = s.slice(1);
  if (s.endsWith("|") && !s.endsWith("\\|")) s = s.slice(0, -1);
  return s.split(/(?<!\\)\|/).map((c) => c.trim().replace(/\\\|/g, "|"));
}

function mdTable(lines, i, out) {
  const head = mdCells(lines[i]);
  const align = mdCells(lines[i + 1]).map((c) => (c.endsWith(":") ? (c.startsWith(":") ? "center" : "right") : c.startsWith(":") ? "left" : ""));
  const row = (cells, tag) => mdEl("tr", head.map((_, k) => {
    const cell = mdEl(tag, mdInline(cells[k] || ""));
    if (align[k]) cell.style.textAlign = align[k];
    return cell;
  }));
  const body = [];
  for (i += 2; i < lines.length && lines[i].trim() && lines[i].includes("|"); i++) body.push(row(mdCells(lines[i]), "td"));
  out.push(mdEl("table", [mdEl("thead", [row(head, "th")]), mdEl("tbody", body)]));
  return i;
}

function mdLink(url, children) {
  let ok = false;
  try {
    ok = ["http:", "https:", "mailto:"].includes(new URL(url).protocol);
  } catch (_) { /* not an absolute URL */ }
  if (!ok) return mdEl("span", children);
  const a = mdEl("a", children);
  a.href = url;
  a.target = "_blank";
  a.rel = "noopener noreferrer";
  return a;
}

const MD_ESCAPABLE = /[\\`*_{}[\]()#+\-.!|~<>]/;
const MD_CODE = /^(`+)([^`]|[^`][\s\S]*?[^`])\1(?!`)/;
const MD_LINK = /^!?\[((?:[^\][]|\[[^\]]*\])*)\]\(\s*<?((?:[^()\s<>]|\([^()\s]*\))*)>?(?:\s+"[^"]*")?\s*\)/;
const MD_AUTOLINK = /^<((?:https?|mailto):[^>\s]+)>/;
const MD_URL = /^https?:\/\/[^\s<]*[^\s<.,:;"')\]!?*_~]/;
const MD_EM = { "*": /^\*([^*\s](?:[^*]*[^*\s])?)\*(?!\*)/, _: /^_([^_\s](?:[^_]*[^_\s])?)_(?![\p{L}\p{N}])/u };
const wordChar = (c) => c !== undefined && /[\p{L}\p{N}]/u.test(c);

function mdInline(s) {
  const out = [];
  let buf = "";
  const flush = () => {
    if (buf) out.push(document.createTextNode(buf));
    buf = "";
  };
  const push = (node, len) => {
    flush();
    out.push(node);
    return len;
  };
  let i = 0;
  while (i < s.length) {
    const ch = s[i];
    const rest = s.slice(i);
    let m;
    if (ch === "\\" && MD_ESCAPABLE.test(s[i + 1] || "")) {
      buf += s[i + 1];
      i += 2;
      continue;
    }
    if (ch === "`" && (m = MD_CODE.exec(rest))) {
      i += push(mdEl("code", [m[2].replace(/^ ([\s\S]*[^ ][\s\S]*) $/, "$1")]), m[0].length);
      continue;
    }
    if ((ch === "[" || (ch === "!" && s[i + 1] === "[")) && (m = MD_LINK.exec(rest))) {
      i += push(mdLink(m[2], mdInline(m[1] || m[2])), m[0].length);
      continue;
    }
    if (ch === "<" && (m = MD_AUTOLINK.exec(rest))) {
      i += push(mdLink(m[1], [m[1]]), m[0].length);
      continue;
    }
    if (ch === "h" && !wordChar(s[i - 1]) && (m = MD_URL.exec(rest))) {
      i += push(mdLink(m[0], [m[0]]), m[0].length);
      continue;
    }
    const two = s.slice(i, i + 2);
    if ((two === "**" || two === "__" || two === "~~") && !(two === "__" && wordChar(s[i - 1]))) {
      const end = s.indexOf(two, i + 2);
      if (end > i + 2 && !/\s/.test(s[i + 2]) && !/\s/.test(s[end - 1]) && !(two === "__" && wordChar(s[end + 2]))) {
        i += push(mdEl(two === "~~" ? "del" : "strong", mdInline(s.slice(i + 2, end))), end + 2 - i);
        continue;
      }
    }
    if (MD_EM[ch] && !(ch === "_" && wordChar(s[i - 1])) && (m = MD_EM[ch].exec(rest))) {
      i += push(mdEl("em", mdInline(m[1])), m[0].length);
      continue;
    }
    buf += ch;
    i++;
  }
  flush();
  return out;
}
