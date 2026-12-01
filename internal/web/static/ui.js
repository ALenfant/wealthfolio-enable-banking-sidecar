// Progressive enhancements; every page works without them.
//   data-confirm on a submit button or its form: ask before submitting.
//   data-busy on a form or button: disable the button while the request runs
//   and show the text given.
document.addEventListener("submit", (e) => {
  const form = e.target;
  const btn = e.submitter;
  const ask = (btn && btn.dataset.confirm) || form.dataset.confirm;
  if (ask && !window.confirm(ask)) {
    e.preventDefault();
    return;
  }
  const busy = (btn && btn.dataset.busy) || form.dataset.busy;
  if (busy && btn) {
    // Disabling the button drops its name/value from the submission.
    if (btn.name) {
      const keep = document.createElement("input");
      keep.type = "hidden";
      keep.name = btn.name;
      keep.value = btn.value;
      form.appendChild(keep);
    }
    setTimeout(() => {
      btn.disabled = true;
      btn.setAttribute("aria-busy", "true");
      btn.textContent = busy;
    });
  }
});

// Choosing a Wealthfolio account sets the start date to the day after its
// last manual activity, and says so.
document.addEventListener("change", (e) => {
  if (e.target.name !== "target" || !e.target.form) return;
  const opt = e.target.selectedOptions[0];
  const form = e.target.form;
  const start = form.querySelector('input[name="start_date"]');
  const hint = form.querySelector("[data-start-hint]");
  if (opt && opt.dataset.start && start) start.value = opt.dataset.start;
  if (hint) {
    hint.textContent = opt && opt.dataset.last
      ? `Last manual activity: ${opt.dataset.last}. Start on ${opt.dataset.start} to avoid duplicates.`
      : "";
  }
});

// Preview: keep the import count current, hold back the opening balance
// while transactions are left out, and filter to possible duplicates.
document.querySelectorAll("[data-js]").forEach((el) => { el.hidden = false; });
document.addEventListener("change", (e) => {
  const form = e.target.form;
  if (e.target.matches("[data-only-overlaps]")) {
    form.querySelector("[data-preview]").classList.toggle("only-overlaps", e.target.checked);
    return;
  }
  if (e.target.name !== "exclude" || !form) return;
  const boxes = form.querySelectorAll('input[name="exclude"]');
  const left = [...boxes].filter((b) => b.checked).length;
  const count = form.querySelector("[data-import-count]");
  if (count) count.textContent = boxes.length - left;
  const opening = form.querySelector('input[name="opening"]');
  if (opening) opening.disabled = left > 0;
});
document.querySelectorAll('input[name="exclude"]').forEach((b) => {
  if (b.checked) b.dispatchEvent(new Event("change", { bubbles: true }));
});

// Copy buttons: data-copy names the element whose text is copied.
document.addEventListener("click", (ev) => {
  const btn = ev.target.closest("[data-copy]");
  if (!btn) return;
  const src = document.querySelector(btn.dataset.copy);
  if (!src || !navigator.clipboard) return;
  navigator.clipboard.writeText(src.textContent.trim()).then(() => {
    const label = btn.textContent;
    btn.textContent = "Copied";
    setTimeout(() => { btn.textContent = label; }, 1500);
  });
});
