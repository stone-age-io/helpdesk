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
already runs the helpdesk recreates its Thing with the same code under
`helpdesk-server`, gives it a NATS user, and then deletes the old type.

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
