# QA test site

A small site to try password sign-in with QA sessions: sign-up with odd password rules, sign-in, reset by email, and
pages that try to get hold of a password. It is a test tool. No release of poimo-agent carries it: it runs from a
checkout of this repo, with Go (the version in `go.mod`) on macOS or Linux.

```sh
go run ./cmd/qa-test-site -settings ~/.qa-test-site/settings.json
```

| | Address |
| --- | --- |
| The test site | <http://localhost:4747> |
| The other site, where no password may end up | <http://localhost:4748> |

Both listen on this machine only. `-port` and `-other-port` change the ports. Use the address with `localhost`: the
site answers to no other name.

Accounts are kept in `~/.qa-test-site/accounts.json` (`-data` changes it), with passwords as salted hashes, so they
survive a restart. Sign-ins and reset codes do not. To start with no accounts, stop the site and delete that file.

## The settings file

It holds a token that can send email as poimo.ai. Keep it out of any repo and of any session's folder, and never paste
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

The site does not start when others can read the file. It sends only to the exact addresses in `recipients`, and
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
- **Bad cases**: a sign-in page that redirects to the other site, one that moves the focus to a frame of the other site,
  and one that prints the typed password. The other site says how many characters it received, and keeps nothing.

The terminal shows whether each reset email was accepted. It never shows a code, a password, an address or the token.

## When the trial ends

Stop the site, delete `~/.qa-test-site/settings.json`, and revoke its token in Cloudflare. poimo's own email uses another
token and does not change.
