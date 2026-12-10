---
name: render-html
description: This session runs under claude-hub - the user reads your replies in a web GUI that renders HTML, CSS, SVG and JavaScript. Use this skill, instead of ASCII art or a text table, whenever a chart, plot, diagram, drawing, mockup, formatted table or small interactive widget would help, or when the user asks to see, show, draw, plot or render something.
---

# Render HTML in the claude-hub GUI

The user reads this session in the claude-hub web GUI. The GUI renders a
fenced code block with the info string `hub-html`, found in your reply text,
as a live view inside the transcript.

## How to do it

Put the block directly in your reply (not in a file, not in a tool call):

````
```hub-html
<h2>Requests per day</h2>
<svg viewBox="0 0 300 100" width="100%">...</svg>
<script>/* optional */</script>
```
````

- Write one self-contained HTML fragment or document: HTML, CSS in `<style>`,
  inline SVG, and JavaScript in `<script>`.
- Add one or two sentences of normal text outside the block that say what
  the view shows. The user can also open the source of the view.
- Several blocks in one reply are allowed. Each one is a separate view.

## Limits of the view

The view runs in an isolated frame. Design for these limits:

- **No network.** Scripts, styles, fonts and images from a URL do not load
  (no CDN, no library by URL), and `fetch`, `XMLHttpRequest` and WebSocket
  fail. Put everything inline. Use inline SVG or `data:` URIs for images.
- **No storage.** `localStorage`, `sessionStorage`, cookies and IndexedDB
  are not available. Keep the state in JavaScript variables.
- **No navigation.** Links, forms that submit, pop-ups, `alert`, `confirm`
  and `prompt` do not work. Use buttons and DOM updates.
- **No way back to you.** The view cannot send data to this session. If you
  need the result of an interaction, ask the user to tell you in the chat.
- **No triple backtick** inside the block: it would end the block.

## Layout

- The view takes the width of the transcript (up to about 900 px), and its
  height follows the content up to 800 px, then it scrolls. Make the layout
  fluid: `width: 100%`, an SVG `viewBox`, no fixed page width.
- The user can have a light or a dark theme. The frame sets
  `color-scheme: light dark`: do not set a page background, use
  `currentColor` or `light-dark()` for your own colours, and check that the
  text is readable in both themes.
- Keep a view small (a target: less than 50 kB). The source is part of your
  reply, so it costs output tokens.

## When not to use it

- For text, lists, or code: answer in plain text.
- For a file that the user wants to keep: write the file with the usual
  tools. A view exists only in the transcript.
