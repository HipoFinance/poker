# Poker

Poker drives [Hipo](https://github.com/HipoFinance/contract)'s validation rounds forward.

## Why it exists

The treasury's participation state machine only advances when someone sends it one of three
external messages:

| message | moves a round |
| --- | --- |
| `participate_in_election` | `open` → `distributing` |
| `vset_changed` | `staked` → `validating`, then `validating` → `held` |
| `finish_participation` | `held` → `recovering` |

Nothing on chain sends them. Until now the only senders were borrower-operated machines, so
whenever those stopped the protocol stopped with them: deferred unstakes missed the time the pool
promised, and a round's `vset_changed` could be lost entirely. That is not hypothetical — the
comment above `get_treasury_state` in `treasury.fc` records an occasion when it cost a round and
left a stake in the elector six hours past `stake_held_until`.

Poker is the driver of last resort. Borrowers keep poking; this is redundancy, not a replacement.

## What it is not

**It holds no wallet and no key.** All three ops are unsigned externals and the treasury calls
`accept_message()` itself, so the sender pays no gas and signs nothing. A fully compromised poker
host can do nothing that an anonymous stranger could not already do.

That is also why the governor retries — `retry_recover_stakes`, `retry_burn_all`,
`retry_burn_ready`, `retry_mint_bill`, `retry_settle_parked` — are deliberately out of scope. They are
internal messages gated on `governor | halter`, except `retry_mint_bill` and `retry_burn_all`, which are
governor only.
Automating them would mean a hot governance key on an always-on
box.

## How it behaves

**It pokes at the first opportunity.** Each transition has a computable moment at which it becomes
legal, so the loop sleeps until that moment rather than polling towards it, and opens a burst
around it: awake one tick before, then **re-sending once a second for ten seconds without reading
anything in between**. Re-reading is what used to make that cadence two seconds rather than one —
a cycle is six liteserver round trips — and the set has already been decided, so the burst just
sends it again and lets the contract's guards filter. Deadlines are measured on the **chain's**
clock,
read from a liteserver, because the treasury's guards compare against a block's `gen_utime` and a
host clock a few seconds fast would fire early on every round forever.

**It watches for a round that does not exist yet.** A participation only appears once the first
loan request for it arrives, and sealed bids arrive a second before the election window. So the
window's opening is a deadline in its own right, known from `get_times` whether or not anyone has
bid: the loop wakes for it, reads every tick for thirty seconds so a round created at the last
moment is found as soon as a read can see it, and polls the rest of the window once a minute. Before
this, a round first bid on at the wire was found up to five minutes late — on 2026-10-07 the poker
woke to find one already staked by a poke sent from elsewhere, 118 seconds into the window.

**Over-poking is free.** Every guard in the treasury runs *before* `accept_message()`, so a
mistimed external is discarded in the compute phase with no transaction committed and nobody
charged. That is what makes the burst, two instances and duplicate borrower pokes all cost nothing.

A consequence worth stating, because it is easy to get wrong: **a refused external is the ordinary
case, not a fault.** It arrives looking like a transport error — the node reports that it could not
apply the message — but it means the message *did* reach the chain and was run. So refusals are
told apart from a real transport failure, logged as one line naming the guard
(`too_soon_to_participate`, `vset_not_changed`, …), counted in `hipo_poker_pokes_rejected_total`
rather than the error counter,
and **counted as sent**: the burst keeps its cadence, because a poke refused for being a second
early wants retrying at once, not in a minute. That is not theoretical — on 2026-09-20 at 18:52:52
`participate_in_election` was refused with `too_soon_to_participate` and accepted at 18:52:54.
Counted as a failure, as it was before, it would have waited until 18:53:52 and a borrower would
have got there first.

Since the burst reads nothing between attempts, the exit code is all it has to reason with, and
`Settled` asks a different question of it than `Expected` does: *should this stop being retried*
rather than *should this warn a human*. They disagree on both interesting codes. **206 is expected
and never settles** — `vset_changed` throws `vset_not_changed` both before a rotation and after a
successful one, because the handler packs the new hash back into the participation, so the code
cannot be read as "done" without a read; retrying a finished round costs a discarded external,
while dropping an unfinished one costs a minute. **An unrecognised code is unexpected and settles**,
so a build that meets something new stops and lets the next full cycle look at the chain.

Telling them apart takes two rules, not one, because endpoints disagree on how to say it. One
answers liteserver code `-701` with `exitcode=NNN` in the text; another answers code `0` and the
sentence *external message was not accepted*, carrying no code at all. Both mean a guard threw.
The second is treated as ordinary and keeps its poke in the burst: the cause is a node that
reports less, not a contract doing something new, and with no code there is nothing to conclude
from.

One rule decides what a send reports when no endpoint accepts it: **a node's verdict outranks a
failure to hear from another node.** A refusal or a duplicate means the message reached a node and
was run; a timeout means an endpoint said nothing, and the last error to arrive is always the
slowest endpoint's. So a refusal is reported even when another endpoint hangs, and once any node
has answered, the rest get one tick to answer too rather than the full five-second timeout — a
node a block ahead can still accept, but a hung endpoint cannot stall the burst.

Two more answers look like failures and are not. Exit code **7** is TVM's type check error and for
these three handlers it has one cause: all of them `udict_get` the participation and hand a miss
straight to `unpack_participation`, so 7 means *the treasury has no such round*. Blind mode
produces it by design, because its candidates are guesses — but so does a sighted cycle, because a
round that has just recovered is deleted, and a poke decided from a read two seconds old still
goes out. The alternative reading, that participations no longer unpack as expected, cannot get
this far: it fails the treasury read first, and that is blind mode. And **`duplicate message`** is a node saying
it already holds this exact external — the two instances build identical bodies on purpose, so one
of them is routinely told the other's copy is queued. That is delivery, counted in
`hipo_poker_pokes_duplicate_total`, and it is free deduplication: two instances cost the network
one message rather than two.

**A successful send proves nothing.** A liteserver accepting the bytes says only that. A poke is
treated as outstanding until the state actually stops asking for it, and
`hipo_poker_unconfirmed_poke_seconds` is the series that says the protocol is not moving.

**A bad read degrades to blind, never to wrong.** The participations dictionary is read from a
positional index of `get_treasury_state`. That index has moved before, and it broke the borrower
tool. So the tuple's length, the type at every index touched, and the exact consumption of every
participation cell are all checked before anything is believed; a mismatch is **blind mode**, which
derives candidate rounds from the network config alone and fires everything plausible, parsing
nothing the treasury returns.

**A chain that cannot answer is a different failure, and gets a different answer.** A read is tried
on every endpoint in turn before it is called failed, because the commonest cause is one node being
a few blocks behind — it reports a current block its own shard client has not reached, and every
read at that block returns `is not in db` while the other endpoint is perfectly well. If they all
fail, the service waits `BlindTransportGrace` before poking blind: blind mode fires two dozen
externals and suspends the halt guard for two hours, which is far too much to buy with a node that
will be fine on the next cycle. A shape error waits for nothing, because every endpoint returns the
same tuple and no amount of retrying will change it.

**It respects a halt without stranding anyone.** `request_loan` checks `stopped?`, so a halted pool
can gain no new requests — an open round then holds only bids placed before the halt, whose
collateral is stuck for as long as the round stays open. `distribute` has the way out:

```func
int elected?  = ~ config_param(config::next_validators).null?();
int too_late? = now() >= min(participate_until, round_since);
if elected? | too_late? {
    ;; reject all requests if already elected or there is not enough time for safe participation
```

Poked once that branch is guaranteed, `distribute` refunds every request and retires the round
without lending a single GRAM. So while `stopped?` is set, the poker waits for it rather than
withholding the message — the borrowers get their collateral back, the round closes, and the halted
pool lends nothing. Settling is never withheld in any mode.

Blind mode cannot see `stopped?`, so it participates normally for two hours — with an alert — and
after that only while config 36 exists, which is the half of the refund condition that needs no
treasury read. Its candidate rounds reach several epochs back from the previous validator set,
because the treasury can hold eight participations while the validator sets name only three — and a
round that missed two rotations is exactly the kind this service exists to rescue.

## Configuration

| variable | meaning |
| --- | --- |
| `TREASURY_ADDRESS` | required |
| `OWN_LITESERVERS` | `host:port@base64key`, comma-separated. Tried first. |
| `GLOBAL_CONFIG_URL` | public liteserver pool, default `https://ton.org/global.config.json` |
| `METRICS_PORT` | default `10000` |
| `TONAPI_MESSAGE_URL` | also submit every send here, default `https://tonapi.io/v2/blockchain/message`; `off` turns it off |
| `DRY_RUN` | compute and log every poke, send none |

Both liteserver sources are optional individually but not together. Own nodes are preferred
because they are closer and answer faster, which is what matters at a deadline; the public pool is
there because own nodes share a failure domain with the validators, and validators going down is
one of the cases this service exists to survive.

Every send also goes to tonapi, which runs its own nodes, in the background. On 2026-10-01 every
liteserver took `finish_participation` for nine and a half minutes without any copy reaching a
collator - a fault in the public overlay, per TON Core. tonapi is a path only: its answer never
counts as a send, an error or a confirmation, because it refuses every early poke with an HTTP
error of its own (406, carrying the treasury's exit code), and counting that would page about every
round. It shows in `hipo_poker_tonapi_submits_total{result}` and in a log line when the result changes.

## Metrics

`hipo_poker_last_read_success_seconds`, `hipo_poker_read_block_seqno`, `hipo_poker_blind_mode`,
`hipo_poker_blind_mode_since_seconds`, `hipo_poker_blind_entries_total`,
`hipo_poker_last_treasury_read_seconds`,
`hipo_poker_unconfirmed_poke_seconds{op,round_since}`, `hipo_poker_pokes_sent_total{op}`,
`hipo_poker_pokes_rejected_total{op,code}`, `hipo_poker_pokes_duplicate_total{op}`,
`hipo_poker_poke_errors_total{op}`,
`hipo_poker_confirmed_transitions_total{op}`, `hipo_poker_treasury_state_fields`,
`hipo_poker_treasury_state_fields_expected`, `hipo_poker_clock_offset_seconds`,
`hipo_poker_clock_synced`, `hipo_poker_last_clock_success_seconds`, `hipo_poker_dry_run`,
`hipo_poker_tonapi_submits_total{result}` (`accepted`, `refused`, `unreachable`; diagnostic only).

`hipo_poker_unconfirmed_poke_seconds` counts only pokes that actually left for a liteserver, and a
poke is confirmed when the *treasury* would no longer accept it — not when this service stops
choosing to send it. Both distinctions exist so the series means "the chain is refusing us" rather
than "something changed on our side".

There is deliberately no per-round participation state here: `gauge` already publishes
`hipo_treasury_participation_state` and the round-lifecycle alerts are built on it. A second
publisher of the same fact would only create a way for the two to disagree.

## Develop

```sh
make test   # go build, go vet, go test
```

The tests need no chain access, and the design is written up in
[the spec](https://github.com/HipoFinance/contract/blob/main/docs/specs/2026-09-18-poke-service.md).
The deployment and its alerting rules live in Hipo's ops repo, which is private; the metrics above
are everything they are built on, so a rule set equivalent to ours can be written from this page.
