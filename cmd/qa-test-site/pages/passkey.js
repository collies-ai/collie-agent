// Forms that use a passkey: data-passkey is the address that starts the request. Pages that ask by themselves:
// data-passkey-now says how. Both write what happened in their data-result.

const meanings = {
  NotAllowedError: "the passkey prompt was cancelled or ran out of time, or this device has no passkey for this site",
  InvalidStateError: "this device already has a passkey for this account",
  NotSupportedError: "this browser cannot use passkeys here",
  SecurityError: "the browser does not allow passkeys on this address",
};

function show(root, text, kind) {
  const result = root.querySelector("[data-result]");
  result.className = `result ${kind}`;
  result.textContent = text;
}

// The site's answer, or an Error with the reason it gave.
async function ask(path, body) {
  const response = await fetch(path, { method: "POST", body });
  const answer = await response.json();
  if (!response.ok) throw new Error(answer.error);
  return answer;
}

// Returns the email of the account that is signed in now. `onAnswer` is called once the browser gave a passkey.
async function usePasskey(path, body, { mediation, signal, onAnswer } = {}) {
  const options = await ask(path, body);
  if (!window.PublicKeyCredential?.parseRequestOptionsFromJSON) {
    throw new Error("This browser is too old for this page, or has no passkeys.");
  }
  const creating = "user" in options;
  const credential = creating
    ? await navigator.credentials.create({ publicKey: PublicKeyCredential.parseCreationOptionsFromJSON(options), signal })
    : await navigator.credentials.get({ publicKey: PublicKeyCredential.parseRequestOptionsFromJSON(options), mediation, signal });
  onAnswer?.();
  const { email } = await ask(creating ? "/passkey/created" : "/passkey/used", JSON.stringify(credential));
  return email;
}

// What went wrong: with its name when it is the browser's, in the site's words when it is the site's.
function explain(error) {
  if (!(error instanceof DOMException)) return error.message;
  return `${error.name}: ${meanings[error.name] ?? error.message}.`;
}

for (const form of document.querySelectorAll("[data-passkey]")) {
  let running;
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    running?.abort(); // the browser takes one request at a time, and an old one may still be waiting
    const mine = running = new AbortController();
    show(form, "Waiting for a passkey…", "");
    try {
      await usePasskey(form.dataset.passkey, new URLSearchParams(new FormData(form)), { signal: mine.signal });
      if (mine === running) location.assign("/account");
    } catch (error) {
      if (mine === running) show(form, `No passkey was accepted. ${explain(error)}`, "error");
    }
  });
}

for (const root of document.querySelectorAll("[data-passkey-now]")) {
  let answered = false;
  show(root, "No answer yet: the page is asking for a passkey.", "");
  usePasskey("/passkey/sign-in", new URLSearchParams(), {
    mediation: root.dataset.passkeyNow,
    onAnswer: () => { answered = true; },
  }).then(
    (email) => show(root, `The page got an answer. Signed in as ${email}.`, "notice"),
    (error) => show(root, `${answered ? "The page got an answer, and the site refused it" : "The page got no answer"}. ${explain(error)}`, "error"),
  );
}
