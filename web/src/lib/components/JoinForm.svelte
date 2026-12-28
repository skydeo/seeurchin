<script lang="ts">
	import { api } from '$lib/api';
	import type { PollView, UserSession } from '$lib/types';
	import JellyfinLogin from './JellyfinLogin.svelte';
	import UrchinMark from './UrchinMark.svelte';

	let {
		poll,
		code,
		update
	}: { poll: PollView; code: string; update: (p: PollView) => void } = $props();

	let name = $state('');
	let passcode = $state('');
	let busy = $state(false);
	let error = $state('');

	// Guests-off polls need a Jellyfin sign-in before the name form.
	let session = $state<UserSession | null>(null);
	let sessionError = $state('');
	const canJoin = $derived(poll.allow_guests || !!session?.authenticated);

	function onSession(s: UserSession) {
		session = s;
		if (s.authenticated && !name.trim()) name = s.display_name;
	}

	$effect(() => {
		if (poll.allow_guests) return;
		api
			.userSession()
			.then(onSession)
			.catch((err) => {
				sessionError = err instanceof Error ? err.message : 'could not check your sign-in';
			});
	});

	async function join(e: Event) {
		e.preventDefault();
		if (!name.trim() || busy) return;
		busy = true;
		error = '';
		try {
			update(await api.join(code, name.trim(), passcode.trim()));
		} catch (err) {
			error = err instanceof Error ? err.message : 'could not join';
		} finally {
			busy = false;
		}
	}
</script>

{#if !canJoin && session?.login_enabled}
	<JellyfinLogin
		heading="Sign in to join “{poll.title}”"
		sub="The host limited this poll to people with a Jellyfin account."
		onsuccess={onSession}
	/>
{:else if canJoin || session || sessionError}
<div class="card mx-auto max-w-sm p-6">
	{#if canJoin}
		<div class="mb-3.5 flex justify-center"><UrchinMark size={46} /></div>
		<h2 class="text-center font-display text-2xl leading-tight font-bold text-ink [overflow-wrap:anywhere]">Join “{poll.title}”</h2>
		<p class="mt-1.5 text-center text-[15px] font-semibold text-muted">Pick a name so others know who’s voting.</p>
		<form onsubmit={join} class="mt-4 space-y-3">
			<input
				bind:value={name}
				maxlength="40"
				placeholder="Your name"
				autocomplete="off"
				class="input text-center text-lg"
			/>
			{#if poll.passcode_required}
				<input
					bind:value={passcode}
					maxlength="40"
					placeholder="Passcode"
					autocomplete="off"
					class="input text-center"
				/>
			{/if}
			{#if error}<p class="text-sm font-semibold text-coral-ink">{error}</p>{/if}
			<button type="submit" disabled={busy || !name.trim()} class="btn btn-primary w-full">
				{busy ? 'Joining…' : 'Join'}
			</button>
		</form>
	{:else if sessionError}
		<p class="text-sm font-semibold text-coral-ink">{sessionError}</p>
	{:else}
		<h2 class="font-title text-lg font-bold text-ink">This poll is closed to guests</h2>
		<p class="mt-1.5 text-sm font-semibold text-muted">
			The host turned off guest access, and account sign-in isn’t set up on this server. Ask them
			to start a new poll that allows guests.
		</p>
	{/if}
</div>
{/if}
