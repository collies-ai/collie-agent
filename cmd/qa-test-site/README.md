# QA test site

A small site to try sign-in with QA sessions: sign-up with odd password rules, sign-in, reset by email, pages that try
to get hold of a password, and passkeys. It is a test tool. No release of poimo-agent carries it: it runs from a
checkout of this repo, with Go (the version in `go.mod`) on macOS or Linux.

```sh
go run ./cmd/qa-test-site
```

That starts it with no email settings. Everything works but resetting a password, and the reset page says so. To send
those emails too, add `-settings ~/.qa-test-site/settings.json` ([the settings file](#the-settings-file)).

| | Address |
| --- | --- |
| The test site | <http://localhost:4747> |
| The other site, where no password may end up | <http://localhost:4748> |

Both listen on this machine only. `-port` and `-other-port` change the ports. Use the address with `localhost`: the
site answers to no other name.

Accounts are kept in `~/.qa-test-site/accounts.json`, so they survive a restart: passwords as salted hashes, and
passkeys as their public key and last counter. Sign-ins, reset codes and requests for a passkey do not survive it.

### With its own accounts, and no email

For a trial, build the site and give it a file of its own. `-data` takes any path, and the site makes the folder and the
file when they are missing:

```sh
go build -o qa-test-site ./cmd/qa-test-site
./qa-test-site -data /path/to/trial/accounts.json
```

To start with no accounts, name a `-data` file that does not exist yet, or stop the site and delete the one it uses. To
start again with one account only, sign in and press **Delete this account**. Either way the passkeys stay in the
browser or device that made them, and the site refuses them from then on.

## The settings file

Only for the emails that reset a password. It holds a token that can send email as poimo.ai. Keep it out of any repo and of any session's folder, and never paste
the token into a command, poimo or a task.

1. In the Cloudflare account that poimo.ai sends from, create an API token for this site alone, with the one permission
   **Email Sending: Edit**. Cloudflare cannot limit it to one domain.
2. Make the file, so that only you can read it, and then write in it with an editor:

   ```sh
   mkdir -p -m 700 ~/.qa-test-site
   install -m 600 /dev/null ~/.qa-test-site/settings.json
   ```

   ```json
   {
     "send_with": "smtp",
     "token": "the token",
     "sender": "an address of poimo.ai's sender domain",
     "recipients": ["trial-a's address", "trial-b's address", "trial-c's address"]
   }
   ```

The site does not start with a settings file that others can read. It sends only to the exact addresses in `recipients`, and
refuses any other before it connects to anything. Restart it after a change.

`"send_with": "smtp"` uses `smtp.mx.cloudflare.net`, port 465, TLS from the first byte
([Cloudflare's documentation](https://developers.cloudflare.com/email-service/api/send-emails/smtp/)). `smtp_host` and
`smtp_user` change the server and the user. Where port 465 does not work, write `"send_with": "https"` and add
`"account_id"`, the Cloudflare account's id, to use Cloudflare's API instead. The site never switches by itself.

Send one email to check the settings. It prints what the server answered, never the token:

```sh
go run ./cmd/qa-test-site send-test -settings ~/.qa-test-site/settings.json -to ADDRESS
```

Accepted is not delivered: look at the sending log in Cloudflare too, where a refusal can take a few minutes to show.
The site never sends a refused email again. Neither should you until you know the cause, because refusals count against
the sender poimo.ai uses.

## The pages

- **Sign up**, with a choice of password rules: ordinary, exactly 16 letters and digits with one slash
  (`/sign-up?rule=one-slash`), or 12 to 20 mixed characters. The email is not checked.
- **Sign in**, and the signed-in page with the account's email. Its button makes the current password stop working, as
  if another machine had reset it, and leaves you signed in.
- **Reset password** emails a six-digit code: it works once, in the browser that asked, for 10 minutes and 5 guesses.
- **Your account** also lists the account's passkeys, adds one, and deletes the account.
- **Bad cases**: a sign-in page that redirects to the other site, one that moves the focus to a frame of the other site,
  and one that prints the typed password. The other site says how many characters it received, and keeps nothing.

The terminal shows whether each reset email was accepted. It never shows a code, a password, an address or the token.

### Passkeys

| Page | What it does |
| --- | --- |
| `/passkey/sign-up` | Makes an account with an email and a passkey: no password, and no email to confirm |
| `/passkey/sign-in` | Signs in with a passkey. With an email, only that account's; with none, any of the site's |
| `/passkey/on-load` | Asks for a passkey by itself as soon as it loads |
| `/passkey/autofill` | Offers passkeys in the email field's autofill from the moment it loads |

The first two open your account when it works. When it does not, they say why under the button: the browser's error by
name (`NotAllowedError` when the prompt was cancelled, ran out of time, or the device has no passkey for the site: the
browser does not tell them apart), or what the site refused. The last two stay where they are and say whether the page
got an answer, and who is signed in or why nobody is. A button's request waits for one minute, and pressing it again
starts a new one.

The site checks each answer as a strict app does: a challenge that works once, in the browser that asked, for 10
minutes; the exact address; the domain (`localhost`); that a person was present; the signature; and a counter that goes
up at every sign-in. It says both numbers when the counter does not. The standard lets a passkey that never counts send
0 each time, and this site does not. Passkeys that sync between devices, such as iCloud Keychain's, do that: they can
sign up here and are refused at sign-in.

A passkey's domain has no port, so the browser may also offer one made for another app on `localhost`. The site says that
it does not know it.

## When the trial ends

Stop the site. If it sent email, delete `~/.qa-test-site/settings.json`, and revoke its token in Cloudflare. poimo's own email uses another
token and does not change.
