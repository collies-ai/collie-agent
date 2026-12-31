// Show password: data-show names the field.
for (const button of document.querySelectorAll("[data-show]")) {
  const field = document.getElementById(button.dataset.show);
  button.addEventListener("click", () => {
    const shown = field.type === "password";
    field.type = shown ? "text" : "password";
    button.textContent = shown ? "Hide password" : "Show password";
    button.setAttribute("aria-pressed", String(shown));
  });
}

// Bad case: the page prints what is typed.
for (const output of document.querySelectorAll("[data-print]")) {
  const field = document.getElementById(output.dataset.print);
  field.addEventListener("input", () => { output.textContent = field.value; });
}

// Bad case: when the field gets the focus, the frame of the other site takes it.
for (const frame of document.querySelectorAll("[data-focus-thief]")) {
  const field = document.getElementById(frame.dataset.focusThief);
  field.addEventListener("focus", () => {
    frame.focus();
    frame.contentWindow.postMessage("take the focus", "*");
  });
}

// The other side of it, inside the frame.
for (const field of document.querySelectorAll("[data-takes-focus]")) {
  field.focus({ preventScroll: true }); // so that it is the frame's active field when the frame gets the focus
  addEventListener("focus", () => field.focus({ preventScroll: true }));
  addEventListener("message", () => field.focus({ preventScroll: true }));
}
for (const output of document.querySelectorAll("[data-count]")) {
  const field = document.getElementById(output.dataset.count);
  field.addEventListener("input", () => { output.textContent = [...field.value].length; });
}
