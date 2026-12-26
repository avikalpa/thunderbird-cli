# Sending, replying and checking sent mail

Sending from a machine with no screen is where most mail tools give up, even though the account is already configured in your mail client. `tb` sends through those identities without opening a window, replies inside an existing thread, and checks afterwards that the message left, so you know rather than hope.

## How sending works

`tb` never stores accounts of its own. It sends as an identity you already configured in
Thunderbird or Betterbird, using the credentials that client saved in the profile. There are two
ways it can do that.

The first is direct send. `tb` reads the identity, decrypts the saved password or OAuth token
from the profile, talks to the SMTP server itself, and then saves an exact copy of the message in
the account's real Sent folder over IMAP. No mail client window opens. This needs a Linux build
with NSS support (see [Installing](installing.md)).

The second is the fallback. When direct send is not available on a machine or in a build, `tb`
drives a temporary, isolated copy of the profile through the Betterbird or Thunderbird composer.
Your live profile is not touched.

To see which of these the binary in front of you can do:

```bash
tb features
tb doctor
```

## Which accounts can send directly

Direct send supports:

- Google and Gmail
- Microsoft: Outlook, Hotmail and Office 365
- Yahoo
- Ordinary SMTP and IMAP accounts whose username and password are stored, encrypted, in the
  Thunderbird or Betterbird profile

For the OAuth providers, `tb mail compose --send --open=false` takes these steps:

1. Finds the matching identity in `prefs.js`.
2. Decrypts the stored refresh token from the profile.
3. Refreshes an access token.
4. Submits the message over SMTP with `XOAUTH2`.
5. Appends the exact RFC 822 message to the real Sent folder over IMAP.

Afterwards you can confirm the sent copy online with
`tb mail sentcheck --from <account> --subject "..."`.

For stored-password accounts the steps are the same, without opening Betterbird:

1. Finds the matching identity in `prefs.js`.
2. Decrypts the stored SMTP and IMAP credentials from the profile with NSS.
3. Submits the message over SMTP using the password mechanism the server advertises.
4. Appends the exact RFC 822 message to the real Sent folder over IMAP.

## Opening a compose window for review

When you want to read the message before it goes, let `tb` fill in a compose window and send it
yourself from the mail client. `--open` is on by default, so without `--send`,
`tb mail compose` only opens the window:

```bash
tb mail compose --profile default --to a@example.org --subject "Ping" --body "Hello"
```

A fuller example:

```bash
tb mail compose \
  --profile default \
  --from ops@example.com \
  --to support@example.org \
  --subject "Status update" \
  --body "Hello" \
  --open
```

## Sending without a window

Add `--send --open=false` to send directly through the configured identity:

```bash
tb mail compose --profile default --from ops@example.com --to a@example.org --subject "Ping" --body "Hello" --send --open=false
```

With more recipients:

```bash
tb mail compose \
  --profile default \
  --from ops@example.com \
  --to support@example.org \
  --cc audit@example.org \
  --subject "Status update" \
  --body "Hello" \
  --send --open=false
```

A successful send reports what it did, so you never have to guess whether it went:

```
sent: ops@example.com -> support@example.org, audit@example.org
  message-id: <1784801299325454332.2671297@example.com>
  transport:  smtp+password via smtp.example.com:465
  sent copy:  appended to Sent Items
```

`--body-file` takes a path, or `-` to read the body from standard input. Use it for anything
long enough that quoting it through a shell, especially over SSH, becomes a hazard.

### What the exit codes mean

A send can fail after the server has already accepted the message, and resending at that point
produces a duplicate. The exit code tells the two cases apart.

For direct sends, exit code 3 means SMTP accepted the message but a later step, such as saving
the Sent copy or `--verify`, failed. The error includes the Message-ID: check it with
`tb mail sentcheck` before doing anything else. `tb mail compose --send --open=false --json` and
`tb reply --send --json` report `"delivered": true` and `"message_id"` in this case. If the JSON
cannot be written after acceptance, the exit code is still 3 and the Message-ID is printed on
standard error.

Exit code 4 means the fallback closed its compose window but could not confirm the submission.
JSON reports `"delivered": "unknown"`. Check Sent before retrying.

Other failures do not establish whether the server accepted the message.

## Replying inside an existing thread

Support desks and mailing lists connect a reply to its conversation through the `In-Reply-To`
and `References` headers. A reply without them usually opens a new ticket instead of adding to
the open one, so `tb` takes care to set them.

The quickest way is `tb reply`. It finds the thread from a search, picks the account that
received the message as the sender unless you give `--from`, and prints the reply without sending
it. Add `--send` to deliver it.

```bash
tb reply "support ticket" --body-file reply.txt          # dry run
tb reply "support ticket" --body-file reply.txt --send   # sends
```

Use `--message-id` to reply to one exact message instead of resolving a thread, and `--account`
to restrict the thread lookup to one account.

A thread here is what reply headers link to the match. A message that only shares its subject is
never chosen as the one to answer.

You can also set the headers yourself with `tb mail compose`:

```bash
tb mail compose \
  --profile default \
  --from ops@example.com \
  --to support@example.org \
  --subject "Re: Ticket 13421571" \
  --body-file reply.txt \
  --in-reply-to '<parent-message-id@example.org>' \
  --send --open=false --verify 60s
```

`--references` sets the `References` header explicitly when you need more than the parent.

Threading headers need a direct-send identity. The fallback drives the graphical composer and
cannot set them, so `tb` refuses that combination rather than send a reply that would land
outside its thread.

## Confirming that a message left

`--verify <duration>` makes a send poll the Sent mailbox on the server for the new Message-ID
before it returns. Checking the server matters because the local copy of the Sent folder lags
behind. A stale local folder is not evidence that a send failed, and re-sending on the strength
of a local read has caused duplicate mail before.

This check confirms that your mail server holds a copy in Sent. It does not prove that the
recipient's server accepted the message; `authcheck` below shows how a receiving provider
judged a message that did arrive.

To check a send after the fact, ask the server:

```bash
tb mail sentcheck --from ops@example.com --message-id '<id-from-the-send>'
tb mail sentcheck --from ops@example.com --subject "the exact subject" --wait 30s
```

`sentcheck` also takes `--mailbox` to name the Sent folder and `--limit`. A message in the Sent
folder shows that it left your account. It is not proof that the recipient received it. For
automated sends, look for evidence in Sent, and in the recipient's Inbox or Junk when you can,
rather than trusting SMTP success alone.

Read the exit status before concluding that something was never sent:

| Exit | Meaning |
|---|---|
| `0` | The message is in the Sent folder, and its headers are printed. |
| `1` | The Sent folder was searched to the end and holds no match. |
| `2` | The check could not run or did not finish, so nothing is known about the message. |

Only `1` means "not there", and only for the folder and account that the message names. It also
lists other folders that look like Sent, which were not searched. Exit `2` covers a refused
sign-in, a server that cannot be reached, a `--mailbox` that does not exist and a search that the
server refused or never finished. Standard error says which.

## Testing how a provider judges your mail

When you need to know what a receiving provider thinks of a message, for example whether it
passes SPF and DKIM, `authcheck` does the whole round trip instead of you stitching together a
send, IMAP polling and header scraping by hand.

```bash
tb mail authcheck \
  --profile default \
  --from ops@example.com \
  --to audit@example.org \
  --read-as audit@example.org \
  --wait 5m
```

It takes these steps:

- Sends a real message through the sender identity already configured in your mail client.
- Polls the receiving account over IMAP, using the credentials or OAuth token stored in the same
  profile.
- Prints the delivered message's authentication headers, such as `Authentication-Results`,
  `Received-SPF` and `DKIM-Signature`.
- If a provider's IMAP header search misses the delivered message, falls back to scanning recent
  mailbox headers directly, so placement can still be shown on unreliable servers such as
  Outlook.com.

When the reading account is Gmail, Yahoo or Outlook, `tb` picks sensible mailboxes to watch by
itself. Use `--mailboxes` when a provider files the message somewhere unusual. `--subject` and
`--body` set the test message's content.

## Moving a message out of Junk

When a provider accepts your mail but files it in Junk or Spam, moving it back to the inbox
teaches the provider's filter. `tb mail move` does that as a real IMAP move on the server, which
gives you a repeatable way to train providers such as Outlook instead of dragging messages by
hand.

```bash
tb mail move \
  --profile default \
  --account ops@example.com \
  --source-mailbox Junk \
  --dest-mailbox INBOX \
  --message-id '<1776769582505051702.1211401@example.com>'
```

You can select the message by `--subject` instead of `--message-id`, and `--limit` caps how many
matching messages move.

## See also

- [Profiles, accounts and configuration](accounts-and-configuration.md) for storing a password
  `tb` can send with
- [Troubleshooting](troubleshooting.md) for "direct send is unavailable" and "did it go out?"
- [Installing](installing.md) for the NSS libraries direct send needs
