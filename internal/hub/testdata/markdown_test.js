"use strict";
// Runs web/markdown.js with a minimal DOM and checks the HTML it builds.
// Usage: node markdown_test.js PATH/TO/markdown.js
const fs = require("fs");
const vm = require("vm");

class Text {
  constructor(t) { this.text = String(t); }
}
class El {
  constructor(tag) {
    this.tagName = tag.toUpperCase();
    this.childNodes = [];
    this.style = {};
    this.dataset = {};
  }
  append(...xs) {
    for (const x of xs) {
      if (x instanceof El && x.tagName === "#FRAG") this.childNodes.push(...x.childNodes);
      else this.childNodes.push(typeof x === "string" ? new Text(x) : x);
    }
  }
}
const document = {
  createElement: (t) => new El(t),
  createTextNode: (t) => new Text(t),
  createDocumentFragment: () => new El("#frag"),
};

const esc = (s) => s.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/>/g, "&gt;");
function html(n) {
  if (n instanceof Text) return esc(n.text);
  const tag = n.tagName.toLowerCase();
  const inner = n.childNodes.map(html).join("");
  if (tag === "#frag") return inner;
  let attrs = "";
  if (n.href !== undefined) attrs += ` href="${n.href}"`;
  if (n.start !== undefined) attrs += ` start="${n.start}"`;
  if (n.dataset.lang) attrs += ` lang="${n.dataset.lang}"`;
  if (n.style.textAlign) attrs += ` align="${n.style.textAlign}"`;
  if (tag === "br" || tag === "hr") return `<${tag}>`;
  return `<${tag}${attrs}>${inner}</${tag}>`;
}

const ctx = vm.createContext({ document, URL });
vm.runInContext(fs.readFileSync(process.argv[2], "utf8"), ctx);
const render = (md) => html(vm.runInContext("renderMarkdown", ctx)(md));

const cases = [
  ["plain", "hello\nworld", "<p>hello<br>world</p>"],
  ["paragraphs", "a\n\nb", "<p>a</p><p>b</p>"],
  ["heading", "# Title\n## Sub ##\n#nohash", "<h1>Title</h1><h2>Sub</h2><p>#nohash</p>"],
  ["inline", "**b** *i* _u_ ~~d~~ `c*d`", "<p><strong>b</strong> <em>i</em> <em>u</em> <del>d</del> <code>c*d</code></p>"],
  ["no emphasis", "2 * 3 * 4, snake_case_name, a**b", "<p>2 * 3 * 4, snake_case_name, a**b</p>"],
  ["nested emphasis", "**bold *it* x**", "<p><strong>bold <em>it</em> x</strong></p>"],
  ["escape", "\\*not\\* \\`x\\`", "<p>*not* `x`</p>"],
  ["html is text", "<script>alert(1)</script> & <b>", "<p>&lt;script&gt;alert(1)&lt;/script&gt; &amp; &lt;b&gt;</p>"],
  ["link", "[the *doc*](https://x.io/a_b) and <https://y.io>", '<p><a href="https://x.io/a_b">the <em>doc</em></a> and <a href="https://y.io">https://y.io</a></p>'],
  ["bare url", "see https://x.io/p_q_r. done", '<p>see <a href="https://x.io/p_q_r">https://x.io/p_q_r</a>. done</p>'],
  ["unsafe link", "[x](javascript:alert(1)) [y](/rel)", "<p><span>x</span> <span>y</span></p>"],
  ["parens in url", "[w](https://w.org/Foo_(bar)).", '<p><a href="https://w.org/Foo_(bar)">w</a>.</p>'],
  ["image is a link", "![alt](https://x.io/i.png)", '<p><a href="https://x.io/i.png">alt</a></p>'],
  ["fence", "```go\nfunc *x* <a>\n\n```\nafter", '<pre><code lang="go">func *x* &lt;a&gt;\n</code></pre><p>after</p>'],
  ["unclosed fence", "~~~\ncode", "<pre><code>code</code></pre>"],
  ["hr", "a\n\n---\nb", "<p>a</p><hr><p>b</p>"],
  ["quote", "> a\n> b\nc\n\nd", "<blockquote><p>a<br>b<br>c</p></blockquote><p>d</p>"],
  ["tight list", "- a\n- b\n  more\n- c", "<ul><li>a</li><li>b<br>more</li><li>c</li></ul>"],
  ["nested list", "1. one\n   - x\n   - y\n2. two", "<ol><li>one<ul><li>x</li><li>y</li></ul></li><li>two</li></ol>"],
  ["ordered start", "3. c\n4. d", '<ol start="3"><li>c</li><li>d</li></ol>'],
  ["loose list", "- a\n\n- b", "<ul><li><p>a</p></li><li><p>b</p></li></ul>"],
  ["list ends", "- a\n\npara", "<ul><li>a</li></ul><p>para</p>"],
  ["list after para", "intro:\n- a\n- b", "<p>intro:</p><ul><li>a</li><li>b</li></ul>"],
  ["code in list", "- a\n  ```\n  x\n  ```", "<ul><li>a<pre><code>x</code></pre></li></ul>"],
  ["table", "| a | b |\n|:--|--:|\n| 1 | `x\\|y` |\n| 2 |", '<table><thead><tr><th align="left">a</th><th align="right">b</th></tr></thead><tbody><tr><td align="left">1</td><td align="right"><code>x|y</code></td></tr><tr><td align="left">2</td><td align="right"></td></tr></tbody></table>'],
];

let failed = 0;
for (const [name, md, want] of cases) {
  const got = render(md);
  if (got !== want) {
    failed++;
    console.log(`FAIL ${name}\n  input: ${JSON.stringify(md)}\n  got:   ${got}\n  want:  ${want}`);
  }
}
if (failed) process.exit(1);
console.log(`ok ${cases.length} cases`);
