function splitNotebookEntries(markdown) {
  const preamble = [];
  const entries = [];
  let lines = preamble;
  let fence = null;
  const body = markdown.replace(/\r\n?/g, "\n")
    .replace(/^---[ \t]*\n[\s\S]*?\n---[ \t]*(?:\n|$)/, "");

  for (const line of body.split("\n")) {
    const marker = line.match(/^ {0,3}(`{3,}|~{3,})(.*)$/);
    if (fence) {
      if (marker && marker[1][0] === fence[0] && marker[1].length >= fence.length && !marker[2].trim()) fence = null;
    } else if (marker) {
      fence = marker[1];
    } else {
      if (/^<!--\s*status:.*?-->\s*$/.test(line)) continue;
      const heading = line.match(/^##[ \t]+(\d{4}-\d{2}-\d{2}(?: \d{2}:\d{2})?)(?=\s|$)/);
      if (heading) {
        lines = [];
        entries.push({ timestamp: heading[1], position: entries.length, lines });
      }
    }
    lines.push(line);
  }

  entries.sort((a, b) => b.timestamp.localeCompare(a.timestamp) || b.position - a.position);
  return { preamble, entries };
}

function orderNotebookEntries(markdown) {
  const { preamble, entries } = splitNotebookEntries(markdown);
  return [preamble, ...entries.map(entry => entry.lines)]
    .map(section => section.join("\n")).join("\n\n");
}

function renderNotebookConclusion(latest, escapeText) {
  return "";
}

function renderNotebookWork(status, markdown, escapeText) {
  return "";
}

function notebookStatusDot(status) {
  const label = {in_progress: "进行中", done: "已完成", error: "错误"};
  if (!Object.hasOwn(label, status)) return "";
  return `<span class="nb-topic-status ${status}" role="img" aria-label="${label[status]}" title="${label[status]}"></span>`;
}
