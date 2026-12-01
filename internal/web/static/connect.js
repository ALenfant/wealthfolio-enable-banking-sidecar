// Keeps the hidden app/country fields of the bank form in sync with the
// selectors (htmx refreshes the bank list; this keeps the POST consistent).
document.addEventListener("change", (e) => {
  const name = e.target.name;
  if (name !== "app" && name !== "country") return;
  const hidden = document.querySelector(`form[action="/connect"][method="post"] input[name="${name}"]`);
  if (hidden) hidden.value = e.target.value;
});
