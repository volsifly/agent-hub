function notebookStatusDot(status) {
  const label = {in_progress: "进行中", done: "已完成", error: "错误"};
  if (!Object.hasOwn(label, status)) return "";
  return `<span class="nb-topic-status ${status}" role="img" aria-label="${label[status]}" title="${label[status]}"></span>`;
}
