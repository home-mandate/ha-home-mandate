<!-- SPDX-License-Identifier: AGPL-3.0-or-later -->
<!--
  Approvers (design README 6.11 section 1; decisions F2, F5, S1–S4): whether normal and
  critical requests reach anyone, one card per person, adding a person, the neutral note in
  Home Assistant's bell, and notifications in this browser for the signed-in person.
  Changes run one after another, each on the state the server answered last, so quick
  clicks never undo each other; controls stay usable meanwhile. A refused change is said
  where it happened and the server's state shows again; a saved one is announced.
  A reload that fails is repeated. While Home Assistant does not answer, the known list
  stays with every device as not checkable, and no phone can be chosen.
  Adding a person needs an explicit device choice when none of the devices is theirs, so
  nobody gets someone else's phone by default. A preselected device never becomes another.
-->
<script lang="ts">
  import { onMount, tick, untrack } from 'svelte';
  import { ApiError } from '../../api/client.ts';
  import type { Approver, ApproverList, ApproverUpdate } from '../../api/types.ts';
  import type { AppState } from '../../app/state.svelte.ts';
  import type { BrowserNotifier } from '../../app/notifier.svelte.ts';
  import { Loader } from '../../app/loader.svelte.ts';
  import { m } from '../../i18n.ts';
  import {
    afterChange,
    ambiguousDevices,
    choosable,
    isLastCritical,
    isLastReachable,
    newApprover,
    ownDevices,
    phoneKey,
    reachesNobodyElse,
    summary,
    updateOf,
    whileUnreachable,
  } from '../../settings/approvers.ts';
  import { optionLabel } from '../../settings/device-text.ts';
  import { lostFocus } from '../../ui/focus.ts';
  import { toasts } from '../../ui/toasts.ts';
  import { cleanUntrusted, isolate } from '../../untrusted.ts';
  import Banner from '../Banner.svelte';
  import Button from '../Button.svelte';
  import ErrorState from '../ErrorState.svelte';
  import Icon from '../Icon.svelte';
  import SelectField from '../SelectField.svelte';
  import Skeleton from '../Skeleton.svelte';
  import Switch from '../Switch.svelte';
  import AmbiguousHints from './AmbiguousHints.svelte';
  import ApproverCard from './ApproverCard.svelte';

  interface Props {
    app: AppState;
    notifier: BrowserNotifier;
    /** The bell switch from the defaults; null while they load. */
    bell: boolean | null;
    onbell: (on: boolean) => void;
  }

  let { app, notifier, bell, onbell }: Props = $props();

  /** Device choice "only in Home-Mandate" (administrators) and "nothing chosen yet". */
  const UI_ONLY = 'ui';
  const NONE = '';

  const id = $props.id();
  const list = new Loader<ApproverList>(() => app.api.approvers());
  let queue: Promise<void> = Promise.resolve();
  let errors = $state<Record<string, string>>({});
  let addError = $state('');
  let announcement = $state('');
  let person = $state('');
  /** The device for that person (phoneKey or UI_ONLY): their own phone at first, else NONE until one is picked. */
  let device = $state(NONE);
  let adding = $state(false);
  let personSelect: HTMLElement | undefined = $state();
  let addGroup: HTMLElement | undefined = $state();

  /** Wait before a failed reload is repeated: doubled each time up to the longest. */
  const RETRY_FIRST_MS = 2000;
  const RETRY_MAX_MS = 30_000;
  let retryDelay = RETRY_FIRST_MS;
  let retryTimer: ReturnType<typeof setTimeout> | undefined;
  let mounted = true;
  /** Home Assistant did not answer at the last reload that could tell. */
  let offline = $state(false);
  /** The first load failed: the error page stays until one works, or someone tries again. */
  let broken = $state(false);
  let latest: Promise<void> = Promise.resolve();

  /**
   * refresh reads the list; if that fails, one more read follows after a pause, until one
   * works. It resolves once no newer read is under way, so that what comes next sees the
   * newest list: an event can start a read that overtakes this one.
   */
  async function refresh(): Promise<void> {
    const mine = list.run();
    latest = mine;
    await mine;
    if (mine === latest) settle();
    for (let run = mine; run !== latest; ) {
      run = latest;
      await run;
    }
  }

  function settle(): void {
    clearTimeout(retryTimer);
    if (list.status === 'ready' && !list.failed) {
      offline = broken = false;
      retryDelay = RETRY_FIRST_MS;
      return;
    }
    if (!list.data) broken = true;
    // Status 0 is the gateway not answering: that says nothing about Home Assistant.
    if (list.failed?.code === 'unavailable' && list.failed.status === 503) offline = true;
    if (!mounted) return;
    retryTimer = setTimeout(reload, retryDelay);
    retryDelay = Math.min(retryDelay * 2, RETRY_MAX_MS);
  }

  const reload = () => void refresh();
  function tryAgain() {
    broken = false;
    reload();
  }
  onMount(() => {
    let connected = app.system?.ha.connected;
    const stop = [
      app.on('approvers.changed', reload),
      app.on('reconnected', reload),
      app.on('system', ({ system }) => {
        if (system.ha.connected === connected) return;
        connected = system.ha.connected;
        // People and phones follow shortly after the connection: ask often again.
        retryDelay = RETRY_FIRST_MS;
        reload();
      }),
    ];
    reload();
    return () => {
      mounted = false;
      clearTimeout(retryTimer);
      stop.forEach((off) => off());
    };
  });

  const data = $derived(list.data && offline ? whileUnreachable(list.data) : list.data);
  const overall = $derived(data ? summary(data.approvers) : null);
  const people = $derived(new Map((data?.candidates.people ?? []).map((p) => [p.user_id, cleanUntrusted(p.name)])));
  const missing = $derived(data ? data.candidates.people.filter((p) => !data.approvers.some((a) => a.user_id === p.user_id)) : []);
  // Nobody is preselected: a filled-in row would read like an approver that exists (#38).
  const chosen = $derived(missing.find((p) => p.user_id === person));
  const personOptions = $derived([
    { value: NONE, label: m.set_approver_add_choose() },
    // The signed-in administrator first: usually the first approver of a household.
    ...[...missing]
      .sort((a, b) => Number(b.user_id === app.session?.user.id) - Number(a.user_id === app.session?.user.id))
      .map((p) => ({ value: p.user_id, label: cleanUntrusted(p.name) })),
  ]);
  const NOT_PICKED = { value: NONE, label: `${m.set_approver_device_label()} …` };
  const deviceOptions = $derived.by(() => {
    if (!data || !chosen) return [];
    const { user_id: userId, is_admin: isAdmin } = chosen;
    const devices = choosable(data.candidates.devices);
    // Nothing to choose from: the row says that this person cannot get requests.
    if (devices.length === 0 && !isAdmin) return [];
    const own = ownDevices(devices, userId);
    const option = (d: (typeof devices)[number]) => ({ value: phoneKey(d), label: optionLabel(d, userId, people) });
    const options = [
      ...own.map(option),
      ...(isAdmin ? [{ value: UI_ONLY, label: m.set_approver_ui() }] : []),
      ...devices.filter((d) => !own.includes(d)).map(option),
    ];
    // With nothing preselected (pick) a device must be chosen, and so once the chosen one is gone.
    return options.some((o) => o.value === device) ? options : [NOT_PICKED, ...options];
  });
  const chosenDevice = $derived(deviceOptions.some((o) => o.value === device) ? device : NONE);
  /** Phones that cannot be chosen for the person being added; empty while nobody is chosen. */
  const ambiguous = $derived(data && chosen ? ambiguousDevices([], data.candidates) : []);
  const me = $derived(data?.approvers.find((a) => a.user_id === app.session?.user.id));

  function errorText(err: unknown, name: string): string {
    // The first change wins: someone else's came first; the list is reloaded after this.
    if (err instanceof ApiError && err.code === 'conflict') return m.set_approver_conflict({ person: isolate(name) });
    if (err instanceof ApiError && err.code === 'invalid_input') {
      if (err.field === '/ui' || err.field === '/ui_critical') return m.set_approver_error_ui();
      if (err.field === '/devices') return m.set_approver_error_devices();
    }
    return m.set_approver_save_failed();
  }

  /** enqueue runs an action after the ones before it; the list is reloaded before the next starts. */
  function enqueue(name: string, action: () => Promise<string>, onerror: (text: string) => void): Promise<void> {
    queue = queue.then(async () => {
      try {
        announcement = await action();
      } catch (err) {
        onerror(errorText(err, name));
      }
      await refresh();
    });
    return queue;
  }

  /** change saves an edit of a person; it resolves to whether that worked. */
  async function change(userId: string, name: string, edit: (u: ApproverUpdate, approver: Approver) => ApproverUpdate | null): Promise<boolean> {
    errors = { ...errors, [userId]: '' };
    let ok = false;
    await enqueue(
      name,
      async () => {
        // The latest state the server gave, not the one the click saw; its version is the base.
        const current = list.data?.approvers.find((a) => a.user_id === userId);
        if (!current || !list.data) throw new Error('gone');
        const update = edit(updateOf(current), current);
        // Someone else changed what this edit is about; the list already shows it.
        if (!update) throw new ApiError('conflict', 0);
        const known = list.data;
        // The change shows now, whether or not the list can be read.
        list.set((await app.api.putApprover(userId, update, known.version)) ?? afterChange(list.data ?? known, current, update));
        ok = true;
        return m.set_approver_saved({ person: isolate(name) });
      },
      (text) => (errors = { ...errors, [userId]: text }),
    );
    return ok;
  }

  /** focusAdding moves the focus to adding a person, to the whole row while nobody can be chosen. */
  function focusAdding() {
    const select = personSelect?.querySelector('select');
    (select && !select.disabled ? select : addGroup)?.focus();
  }

  // Home Assistant gone, or a phone, can take the focus from the row that adds a person.
  $effect.pre(() => {
    void [data, offline];
    const el = document.activeElement;
    const group = untrack(() => addGroup);
    if (!el || el === group || !group?.contains(el)) return;
    void tick().then(() => {
      if (lostFocus(el)) focusAdding();
    });
  });

  /**
   * pick chooses the person to add, with their own phone if they have one, otherwise an
   * administrator with answering in Home-Mandate; never with a phone that is not theirs.
   */
  function pick(userId: string) {
    person = userId;
    const own = ownDevices(choosable(data?.candidates.devices ?? []), userId)[0];
    const fallback = chosen?.is_admin ? UI_ONLY : NONE;
    device = own ? phoneKey(own) : fallback;
  }

  async function remove(userId: string, name: string) {
    // The same error again would not be read out if its text stayed.
    errors = { ...errors, [userId]: '' };
    await enqueue(
      name,
      async () => {
        if (!list.data) throw new Error('gone');
        await app.api.deleteApprover(userId, list.data.version);
        // They are gone, whether or not the list can be read now.
        const known = list.data;
        list.set({ ...known, approvers: known.approvers.filter((a) => a.user_id !== userId) });
        return m.set_approver_removed({ person: isolate(name) });
      },
      (text) => (errors = { ...errors, [userId]: text }),
    );
    await tick();
    // Once the card is gone the focus goes to adding a person; else it stays at the card, which says why.
    if (!list.data?.approvers.some((a) => a.user_id === userId)) focusAdding();
  }

  async function test(userId: string, name: string) {
    try {
      const { devices } = await app.api.testApprover(userId);
      const total = devices.length;
      const sent = devices.filter((d) => d.sent).length;
      if (sent === 0) toasts.show({ kind: 'error', text: m.set_approver_test_failed() });
      // Not a success: it stays until dismissed, with the warning icon.
      else if (sent < total) toasts.show({ kind: 'error', text: m.set_approver_test_partly({ sent, total, person: isolate(name) }) });
      else toasts.show({ kind: 'success', text: m.set_approver_test_sent({ person: isolate(name) }) });
    } catch {
      toasts.show({ kind: 'error', text: m.set_approver_test_failed() });
    }
    // Sending can find out about a phone: its state shows at the device.
    reload();
  }

  async function add() {
    const p = chosen;
    if (!p || !data || chosenDevice === NONE || adding || offline) return;
    const candidate = choosable(data.candidates.devices).find((d) => phoneKey(d) === chosenDevice);
    if (chosenDevice !== UI_ONLY && !candidate) return;
    const update = newApprover(p.user_id, candidate ?? null);
    adding = true;
    addError = '';
    let ok = false;
    await enqueue(
      cleanUntrusted(p.name),
      async () => {
        if (!list.data) throw new Error('gone');
        // Someone else added them meanwhile: this would replace what they set up.
        if (list.data.approvers.some((a) => a.user_id === p.user_id)) throw new ApiError('conflict', 0);
        const known = list.data;
        list.set((await app.api.putApprover(p.user_id, update, known.version)) ?? afterChange(list.data ?? known, p, update));
        ok = true;
        return m.set_approver_added({ person: isolate(cleanUntrusted(p.name)) });
      },
      (text) => (addError = text),
    );
    adding = false;
    if (ok) {
      pick(NONE);
    }
  }
</script>

<p class="hm-visually-hidden" role="status">{announcement}</p>
<p class="desc">{m.set_approvers_desc()}</p>

{#if !data && (broken || list.status === 'error')}
  <ErrorState title={m.settings_error_title()} body={m.settings_error_body()} onretry={tryAgain} />
{:else if !data}
  <Skeleton lines={['50%', '80%', '60%']} />
{:else}
  {#if overall === 'none'}
    <Banner kind="critical" quiet body={m.set_approvers_min()} />
  {:else if overall === 'ui_only'}
    <Banner kind="warning" quiet body={m.set_approvers_reach_ui_only()} />
  {:else if overall === 'no_critical'}
    <Banner kind="warning" quiet body={m.set_approvers_reach_no_critical()} />
  {:else if overall === 'critical_ui_only'}
    <Banner kind="warning" quiet body={m.set_approvers_reach_critical_ui()} />
  {:else}
    <p class="ok">{m.set_approvers_reach_ok()}</p>
  {/if}

  {#if data.approvers.length === 0}<p class="muted">{m.set_approvers_empty()}</p>{/if}

  <div class="cards">
    {#each data.approvers as approver (approver.user_id)}
      <ApproverCard
        {approver}
        {offline}
        isAdmin={data.candidates.people.find((p) => p.user_id === approver.user_id)?.is_admin ?? false}
        candidates={data.candidates}
        {people}
        last={isLastReachable(data.approvers, approver.user_id)}
        lastCritical={isLastCritical(data.approvers, approver.user_id)}
        alone={reachesNobodyElse(data.approvers, approver.user_id, 'normal')}
        aloneCritical={reachesNobodyElse(data.approvers, approver.user_id, 'critical')}
        error={errors[approver.user_id] ?? ''}
        onchange={(edit) => change(approver.user_id, approver.name, edit)}
        ontest={() => test(approver.user_id, approver.name)}
        onremove={() => void remove(approver.user_id, approver.name)}
      />
    {/each}
  </div>

  <div class="add" role="group" tabindex="-1" aria-labelledby="{id}-add" bind:this={addGroup}>
    <span id="{id}-add" class="hm-visually-hidden">{m.set_approver_add()}</span>
    {#if missing.length === 0}
      <p class="muted">{m.set_approver_add_none()}</p>
    {:else}
      <div class="add-row" bind:this={personSelect}>
        <SelectField
          label={m.set_approver_add_label()}
          value={chosen?.user_id ?? NONE}
          options={personOptions}
          disabled={offline}
          onchange={pick}
        />
        {#if !chosen}
          <Button icon="plus" disabled onclick={add}>{m.set_approver_add()}</Button>
        {:else if deviceOptions.length > 0}
          <SelectField label={m.set_approver_device_label()} value={chosenDevice} options={deviceOptions} disabled={offline} onchange={(v) => (device = v)} />
          <Button icon="plus" busy={adding} disabled={chosenDevice === NONE || offline} onclick={add}>{m.set_approver_add()}</Button>
        {:else if ambiguous.length === 0 && !offline}
          <p class="muted">{m.set_approver_no_device()}</p>
        {/if}
      </div>
      {#if !offline}<AmbiguousHints devices={ambiguous} />{/if}
    {/if}
    <!-- Also once nobody is left to add: someone else may have added the last one. -->
    <p class="error" role="alert">{#if addError}<Icon name="warning" size={16} />{addError}{/if}</p>
  </div>
{/if}

<div class="extra">
  <Switch checked={bell ?? false} label={m.set_bell()} description={m.set_bell_desc()} disabled={bell === null} onchange={onbell} />

  {#if me?.ui}
    <div class="notify">
      <span class="label">{m.set_browser_notify()}</span>
      <span class="muted">{m.set_browser_notify_desc()}</span>
      {#if notifier.state === 'unsupported'}
        <span class="muted">{m.set_browser_notify_unsupported()}</span>
      {:else if notifier.state === 'blocked'}
        <span class="muted">{m.set_browser_notify_denied()}</span>
      {:else if notifier.state === 'on'}
        <span>{m.set_browser_notify_on()}</span>
        <Button variant="text" onclick={() => notifier.disable()}>{m.set_browser_notify_off()}</Button>
      {:else}
        <Button onclick={() => void notifier.enable()}>{m.set_browser_notify_allow()}</Button>
      {/if}
    </div>
  {/if}
</div>

<style>
  .desc,
  .ok,
  .muted {
    margin: 0;
    color: var(--hm-color-text-muted);
  }
  .ok {
    color: var(--hm-color-positive-fg);
    font-weight: var(--hm-font-weight-medium);
  }
  .cards {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-4);
  }
  .add {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-2);
  }
  .add-row {
    display: flex;
    flex-wrap: wrap;
    align-items: flex-end;
    gap: var(--hm-space-3);
  }
  .add-row > :global(.field) {
    flex: 1 1 200px;
  }
  .error {
    display: flex;
    gap: 6px;
    margin: 0;
    font-size: var(--hm-font-size-sm);
    color: var(--hm-color-danger-fg);
  }
  .extra {
    display: flex;
    flex-direction: column;
    gap: var(--hm-space-4);
    padding-block-start: var(--hm-space-4);
    border-block-start: var(--hm-border-width) solid var(--hm-color-border-subtle);
  }
  .notify {
    display: flex;
    flex-direction: column;
    align-items: flex-start;
    gap: var(--hm-space-2);
  }
  .label {
    font-size: 15px;
    font-weight: var(--hm-font-weight-semibold);
  }
</style>
