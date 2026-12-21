# The helpdesk contract

What the organization the helpdesk runs in needs on the platform: its Thing
Type and NATS role. That is the operator organization when it serves managed
organizations, or any organization when it runs alone. It is a `stone`
template, applied once, as an owner or admin of that organization:

```sh
stone org switch <org>
stone apply --template contract/ --dry-run
stone apply --template contract/
```

Applying it again updates the organization to this version and changes
nothing that already matches. See `stone apply --help` (TEMPLATES).

| Thing Type | Process | NATS role |
|---|---|---|
| `helpdesk-server` | the helpdesk server | `helpdesk` |

The Thing Type was `helpdesk`, with the prefix `app.helpdesk.{thing}`, before
ADR 0011 in platform-docs. A Thing's type can't change, so an organization that
already runs the helpdesk recreates its Thing under `helpdesk-server`:

1. Apply this folder. It creates `helpdesk-server` beside the old type.
2. Deactivate the old Thing, which revokes its NATS credential. Then delete the
   Thing and its NATS user. The platform refuses to delete a Thing whose NATS
   user is still active, and a NATS user left behind keeps the username that
   the new Thing needs.
3. Create a Thing with the same code under `helpdesk-server`, with a NATS user
   on the `helpdesk` role.
4. Start the helpdesk once with the new Thing's password in
   `HELPDESK_PLATFORM_PASSWORD`. If it has no `platform:` settings, give it the new
   Thing's creds file instead.
5. Delete the `helpdesk` type.

The process is off the bus from step 2 to step 4. The reasons are in
[ADR 0011](https://github.com/stone-age-io/platform-docs/blob/main/docs/decisions/0011-application-roots-and-managed-apps.md#moving-an-existing-thing-to-a-renamed-type).

A managed organization needs nothing from this folder. Its tickets reach the
helpdesk through the `helpdesk.>` export the platform creates for it, and
arrive as `helpdesk.{org}.cmd.tickets.create`.

**Clients in the helpdesk's own organization** file tickets on
`helpdesk.cmd.tickets.create`, filed under `nats.org_code`. Give their roles
publish on `helpdesk.cmd.tickets.>` only. A role with `helpdesk.>` or
`helpdesk.*.cmd.>` in the operator organization can file a ticket as any
managed organization: there the org in the subject is trusted because only the
import delivers it.

Keep the role in step with `internal/subjects` and the stream names in
`config`.
