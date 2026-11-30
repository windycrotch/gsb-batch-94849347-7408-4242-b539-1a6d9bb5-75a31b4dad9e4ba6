use std::cmp::Ordering;
use std::collections::{BTreeMap, BinaryHeap, HashMap};
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering as AtomicOrdering};
use std::time::Duration;

use async_trait::async_trait;
use tokio::sync::{Mutex, mpsc, watch};
use tokio::time::{Instant, MissedTickBehavior};

use crate::session::PlayerKey;
use crate::state_hash::StateHash;
use crate::{Error, Result};

mod replay_player;
pub use replay_player::{ReplayDriver, ReplayStats, play_replay};

#[derive(Debug, Clone)]
#[non_exhaustive]
pub struct RoomConfig {
    pub tick_rate: u32,
    pub input_delay_ticks: u64,
    pub max_future_input_ticks: u64,
    pub command_capacity: usize,
    /// Maximum commands retained in the scheduler between ticks.
    pub max_pending_commands: usize,
    pub max_commands_per_tick: usize,
    pub snapshot_interval: u64,
    pub rollback_window_ticks: u64,
    pub max_snapshot_bytes: usize,
    pub publish_timeout: Duration,
}

impl Default for RoomConfig {
    fn default() -> Self {
        Self {
            tick_rate: 30,
            input_delay_ticks: 2,
            max_future_input_ticks: 600,
            command_capacity: 1024,
            max_pending_commands: 4096,
            max_commands_per_tick: 256,
            snapshot_interval: 2,
            rollback_window_ticks: 0,
            max_snapshot_bytes: 16 << 20,
            publish_timeout: Duration::from_millis(50),
        }
    }
}

impl RoomConfig {
    fn validate(&self) -> Result<()> {
        if !(1..=240).contains(&self.tick_rate)
            || self.max_future_input_ticks == 0
            || self.command_capacity == 0
            || self.max_pending_commands == 0
            || self.max_commands_per_tick == 0
            || self.snapshot_interval == 0
            || self.rollback_window_ticks > 10_000
            || self.max_snapshot_bytes == 0
            || self.publish_timeout.is_zero()
        {
            return Err(Error::InvalidConfig("invalid room limits".into()));
        }
        Ok(())
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Command<T> {
    pub player: PlayerKey,
    pub sequence: u64,
    pub value: T,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Tick {
    pub number: u64,
    pub delta: Duration,
    pub elapsed: Duration,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Finalization {
    pub room_id: Arc<str>,
    pub through_tick: u64,
    pub elapsed: Duration,
}

#[derive(Debug, Clone)]
pub struct Snapshot<S> {
    pub room_id: Arc<str>,
    pub tick: u64,
    pub elapsed: Duration,
    pub state: S,
    pub state_hash: StateHash,
}

#[async_trait]
pub trait SnapshotPublisher<S>: Send + Sync + 'static {
    async fn publish(&self, snapshot: Snapshot<S>) -> Result<()>;
    fn force_keyframe(&self) {}
}

#[async_trait]
/// Authoritative room state machine driven by Elura's realtime runtime.
///
/// The implementation owns deterministic game state. Elura schedules commands,
/// advances ticks, creates canonical snapshots, and optionally restores an
/// earlier snapshot during rollback.
pub trait AuthoritativeSimulation: Send + 'static {
    type Command: Send + Clone + 'static;
    type Snapshot: Send + Sync + Clone + 'static;
    async fn apply(&mut self, command: Command<Self::Command>) -> Result<()>;
    async fn step(&mut self, tick: Tick) -> Result<()>;
    async fn snapshot(&self, tick: Tick) -> Result<Self::Snapshot>;
    /// Encodes a snapshot into stable binary bytes for hashing and replay.
    ///
    /// The same logical state must produce exactly the same bytes across
    /// processes. Prefer fixed-width fields and sorted map iteration.
    fn encode_snapshot(&self, snapshot: &Self::Snapshot) -> Result<Vec<u8>>;
    async fn restore(&mut self, _tick: Tick, _snapshot: Self::Snapshot) -> Result<()> {
        Err(Error::Unavailable)
    }
}

#[async_trait]
pub trait RoomObserver<C, S>: Send + Sync + 'static {
    async fn command(&self, _tick: u64, _command: &Command<C>) -> Result<()> {
        Ok(())
    }
    async fn tick(&self, _tick: Tick) -> Result<()> {
        Ok(())
    }
    async fn snapshot(&self, _tick: Tick, _snapshot: &S, _hash: StateHash) -> Result<()> {
        Ok(())
    }
    /// Reports the inclusive Tick range that was deterministically replayed.
    ///
    /// The callback runs after the replay finished, so every `snapshot`
    /// notification for the same range is delivered after this call. Snapshots
    /// produced while replaying are never observed as confirmations.
    async fn rollback(&self, _from: u64, _through: u64) -> Result<()> {
        Ok(())
    }
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct RoomStats {
    pub current_tick: u64,
    pub finalized_tick: u64,
    pub ticks_completed: u64,
    pub tick_failures: u64,
    pub tick_duration_nanos: u64,
    pub max_tick_duration_nanos: u64,
    pub commands_accepted: u64,
    pub commands_queue_full: u64,
    pub command_queue_depth: u64,
    pub commands_received: u64,
    pub commands_applied: u64,
    pub commands_rejected: u64,
    pub duplicates: u64,
    pub late_commands: u64,
    pub snapshots_created: u64,
    pub snapshot_errors: u64,
    pub publications_completed: u64,
    pub publication_errors: u64,
    pub observer_errors: u64,
    pub rollbacks_completed: u64,
    pub rollback_failures: u64,
    pub ticks_resimulated: u64,
    pub finalization_updates: u64,
}

#[derive(Default)]
struct Counters {
    ticks: AtomicU64,
    tick_failures: AtomicU64,
    tick_nanos: AtomicU64,
    max_tick_nanos: AtomicU64,
    accepted: AtomicU64,
    queue_full: AtomicU64,
    received: AtomicU64,
    applied: AtomicU64,
    rejected: AtomicU64,
    duplicates: AtomicU64,
    late: AtomicU64,
    snapshots: AtomicU64,
    snapshot_errors: AtomicU64,
    published: AtomicU64,
    publication_errors: AtomicU64,
    observer_errors: AtomicU64,
    rollbacks: AtomicU64,
    rollback_failures: AtomicU64,
    resimulated: AtomicU64,
    finalizations: AtomicU64,
}

struct Submitted<T> {
    target: u64,
    command: Command<T>,
}

/// One late command accepted for a rollback replay but not yet committed.
struct LateInput<T> {
    target: u64,
    command: Command<T>,
}

/// Commands that arrived after their target Tick had already been simulated.
struct LateBatch<T> {
    /// Earliest affected Tick, i.e. the first Tick that must be replayed.
    from: u64,
    /// Accepted commands in arrival order.
    inputs: Vec<LateInput<T>>,
    /// Highest staged sequence per player, committed only when replay succeeds.
    sequences: HashMap<PlayerKey, u64>,
}

#[derive(Clone)]
struct Scheduled<T> {
    target: u64,
    order: u64,
    command: Command<T>,
}
impl<T> PartialEq for Scheduled<T> {
    fn eq(&self, other: &Self) -> bool {
        self.target == other.target && self.order == other.order
    }
}
impl<T> Eq for Scheduled<T> {}
impl<T> PartialOrd for Scheduled<T> {
    fn partial_cmp(&self, other: &Self) -> Option<Ordering> {
        Some(self.cmp(other))
    }
}
impl<T> Ord for Scheduled<T> {
    fn cmp(&self, other: &Self) -> Ordering {
        other
            .target
            .cmp(&self.target)
            .then_with(|| other.order.cmp(&self.order))
    }
}

struct TickRecord<C, S> {
    commands: Vec<Command<C>>,
    snapshot: S,
    hash: StateHash,
}
struct Runtime<C, S> {
    receiver: mpsc::Receiver<Submitted<C>>,
    pending: BinaryHeap<Scheduled<C>>,
    history: BTreeMap<u64, TickRecord<C, S>>,
    sequences: HashMap<PlayerKey, u64>,
    order: u64,
    initialized: bool,
    /// Set when a rollback cannot restore a trustworthy state.
    ///
    /// Once poisoned, the room refuses every later tick instead of advancing a
    /// partially replayed simulation.
    poisoned: bool,
}

pub struct Room<S: AuthoritativeSimulation> {
    id: Arc<str>,
    config: RoomConfig,
    delta: Duration,
    simulation: Mutex<S>,
    runtime: Mutex<Runtime<S::Command, S::Snapshot>>,
    sender: mpsc::Sender<Submitted<S::Command>>,
    snapshots: watch::Sender<Option<S::Snapshot>>,
    finalizations: watch::Sender<Option<Finalization>>,
    current: AtomicU64,
    finalized: AtomicU64,
    running: AtomicBool,
    counters: Arc<Counters>,
    observer: Option<Arc<dyn RoomObserver<S::Command, S::Snapshot>>>,
    publisher: Option<Arc<dyn SnapshotPublisher<S::Snapshot>>>,
}

impl<S: AuthoritativeSimulation> Room<S> {
    pub fn new(id: impl Into<Arc<str>>, config: RoomConfig, simulation: S) -> Result<Self> {
        Self::with_observer(id, config, simulation, None)
    }
    pub fn with_observer(
        id: impl Into<Arc<str>>,
        config: RoomConfig,
        simulation: S,
        observer: Option<Arc<dyn RoomObserver<S::Command, S::Snapshot>>>,
    ) -> Result<Self> {
        config.validate()?;
        let id = id.into();
        if id.is_empty() || id.len() > 128 {
            return Err(Error::InvalidConfig("invalid room id".into()));
        }
        let (sender, receiver) = mpsc::channel(config.command_capacity);
        let (snapshots, _) = watch::channel(None);
        let (finalizations, _) = watch::channel(None);
        let delta = Duration::from_secs_f64(1.0 / config.tick_rate as f64);
        Ok(Self {
            id,
            config,
            delta,
            simulation: Mutex::new(simulation),
            runtime: Mutex::new(Runtime {
                receiver,
                pending: BinaryHeap::new(),
                history: BTreeMap::new(),
                sequences: HashMap::new(),
                order: 0,
                initialized: false,
                poisoned: false,
            }),
            sender,
            snapshots,
            finalizations,
            current: AtomicU64::new(0),
            finalized: AtomicU64::new(0),
            running: AtomicBool::new(false),
            counters: Arc::new(Counters::default()),
            observer,
            publisher: None,
        })
    }

    pub fn with_publisher(mut self, publisher: Arc<dyn SnapshotPublisher<S::Snapshot>>) -> Self {
        self.publisher = Some(publisher);
        self
    }
    pub fn id(&self) -> &str {
        &self.id
    }
    pub fn current_tick(&self) -> u64 {
        self.current.load(AtomicOrdering::Acquire)
    }
    pub fn finalized_tick(&self) -> u64 {
        self.finalized.load(AtomicOrdering::Acquire)
    }
    pub const fn tick_rate(&self) -> u32 {
        self.config.tick_rate
    }
    pub const fn input_delay_ticks(&self) -> u64 {
        self.config.input_delay_ticks
    }
    pub const fn rollback_window_ticks(&self) -> u64 {
        self.config.rollback_window_ticks
    }

    pub async fn canonical_state(&self) -> Result<Vec<u8>> {
        let simulation = self.simulation.lock().await;
        let snapshot = simulation.snapshot(self.tick(self.current_tick())).await?;
        self.encode(&*simulation, &snapshot)
    }
    pub fn subscribe_snapshots(&self) -> watch::Receiver<Option<S::Snapshot>> {
        self.snapshots.subscribe()
    }
    pub fn subscribe_finalizations(&self) -> watch::Receiver<Option<Finalization>> {
        self.finalizations.subscribe()
    }
    pub fn try_submit(&self, command: Command<S::Command>) -> Result<()> {
        self.try_submit_at(
            self.current_tick() + self.config.input_delay_ticks + 1,
            command,
        )
    }
    pub async fn submit(&self, command: Command<S::Command>) -> Result<()> {
        self.submit_at(
            self.current_tick() + self.config.input_delay_ticks + 1,
            command,
        )
        .await
    }
    pub fn try_submit_at(&self, target: u64, command: Command<S::Command>) -> Result<()> {
        self.validate(target, &command)?;
        match self.sender.try_send(Submitted { target, command }) {
            Ok(()) => {
                self.counters.accepted.fetch_add(1, AtomicOrdering::Relaxed);
                Ok(())
            }
            Err(_) => {
                self.counters
                    .queue_full
                    .fetch_add(1, AtomicOrdering::Relaxed);
                Err(Error::QueueFull)
            }
        }
    }
    pub async fn submit_at(&self, target: u64, command: Command<S::Command>) -> Result<()> {
        self.validate(target, &command)?;
        self.sender
            .send(Submitted { target, command })
            .await
            .map_err(|_| Error::Unavailable)?;
        self.counters.accepted.fetch_add(1, AtomicOrdering::Relaxed);
        Ok(())
    }
    fn validate(&self, target: u64, command: &Command<S::Command>) -> Result<()> {
        let current = self.current_tick();
        if target == 0
            || command.player.validate().is_err()
            || command.sequence == 0
            || target > current.saturating_add(self.config.max_future_input_ticks)
        {
            return Err(Error::InvalidConfig("invalid room command".into()));
        }
        if target <= current
            && (self.config.rollback_window_ticks == 0 || target <= self.finalized_tick())
        {
            return Err(Error::InvalidConfig("target tick cannot be changed".into()));
        }
        Ok(())
    }
    pub async fn advance(&self) -> Result<()> {
        if self.running.load(AtomicOrdering::Acquire) {
            return Err(Error::InvalidConfig("room is running".into()));
        }
        self.advance_one().await
    }
    pub async fn run(&self, mut shutdown: watch::Receiver<bool>) -> Result<()> {
        if self.running.swap(true, AtomicOrdering::AcqRel) {
            return Err(Error::InvalidConfig("room already running".into()));
        }
        let mut timer = tokio::time::interval_at(Instant::now() + self.delta, self.delta);
        timer.set_missed_tick_behavior(MissedTickBehavior::Skip);
        let result = loop {
            tokio::select! {changed=shutdown.changed()=>if changed.is_err()||*shutdown.borrow(){break Ok(())},_=timer.tick()=>self.advance_one().await?,}
        };
        self.running.store(false, AtomicOrdering::Release);
        result
    }
    async fn advance_one(&self) -> Result<()> {
        let started = Instant::now();
        let result = self.advance_inner().await;
        let nanos = started.elapsed().as_nanos() as u64;
        self.counters
            .tick_nanos
            .fetch_add(nanos, AtomicOrdering::Relaxed);
        self.counters
            .max_tick_nanos
            .fetch_max(nanos, AtomicOrdering::Relaxed);
        if result.is_err() {
            self.counters
                .tick_failures
                .fetch_add(1, AtomicOrdering::Relaxed);
        }
        result
    }

    async fn advance_inner(&self) -> Result<()> {
        let mut runtime = self.runtime.lock().await;
        if runtime.poisoned {
            return Err(Error::Unavailable);
        }
        let mut simulation = self.simulation.lock().await;
        self.initialize(&mut runtime, &simulation).await?;
        if let Some(late) = self.drain(&mut runtime) {
            self.resimulate(&mut runtime, &mut simulation, late).await?
        }
        let current = self.current_tick();
        let number = current + 1;
        let tick = self.tick(number);
        let mut commands = Vec::new();
        for _ in 0..self.config.max_commands_per_tick {
            let Some(next) = runtime.pending.peek() else {
                break;
            };
            if next.target > number {
                break;
            }
            let Some(item) = runtime.pending.pop() else {
                break;
            };
            if let Some(o) = &self.observer
                && let Err(error) = o.command(number, &item.command).await
            {
                self.counters
                    .observer_errors
                    .fetch_add(1, AtomicOrdering::Relaxed);
                tracing::warn!(room_id = %self.id, tick = number, %error, "Realtime command observer failed");
            }
            match simulation.apply(item.command.clone()).await {
                Ok(()) => {
                    self.counters.applied.fetch_add(1, AtomicOrdering::Relaxed);
                    commands.push(item.command)
                }
                Err(_) => {
                    self.counters.rejected.fetch_add(1, AtomicOrdering::Relaxed);
                }
            }
        }
        simulation.step(tick).await?;
        if let Some(o) = &self.observer
            && let Err(error) = o.tick(tick).await
        {
            self.counters
                .observer_errors
                .fetch_add(1, AtomicOrdering::Relaxed);
            tracing::warn!(room_id = %self.id, tick = number, %error, "Realtime tick observer failed");
        }
        let (snapshot, hash) = self.capture(&simulation, tick).await?;
        runtime.history.insert(
            number,
            TickRecord {
                commands,
                snapshot: snapshot.clone(),
                hash,
            },
        );
        self.current.store(number, AtomicOrdering::Release);
        self.counters.ticks.fetch_add(1, AtomicOrdering::Relaxed);
        if number.is_multiple_of(self.config.snapshot_interval) {
            self.publish_snapshot(tick, &snapshot, hash).await;
        }
        let through = number.saturating_sub(self.config.rollback_window_ticks);
        if through > self.finalized_tick() {
            self.finalized.store(through, AtomicOrdering::Release);
            self.finalizations.send_replace(Some(Finalization {
                room_id: self.id.clone(),
                through_tick: through,
                elapsed: self.tick(through).elapsed,
            }));
            self.counters
                .finalizations
                .fetch_add(1, AtomicOrdering::Relaxed);
        }
        runtime.history.retain(|tick, _| *tick >= through);
        Ok(())
    }
    async fn initialize(&self, r: &mut Runtime<S::Command, S::Snapshot>, s: &S) -> Result<()> {
        if !r.initialized {
            let (snapshot, hash) = self.capture(s, self.tick(0)).await?;
            r.history.insert(
                0,
                TickRecord {
                    commands: Vec::new(),
                    snapshot,
                    hash,
                },
            );
            r.initialized = true
        }
        Ok(())
    }
    fn drain(&self, r: &mut Runtime<S::Command, S::Snapshot>) -> Option<LateBatch<S::Command>> {
        let current = self.current_tick();
        let finalized = self.finalized_tick();
        let mut late: Option<LateBatch<S::Command>> = None;
        let mut staged: HashMap<u64, usize> = HashMap::new();
        while let Ok(input) = r.receiver.try_recv() {
            self.counters.received.fetch_add(1, AtomicOrdering::Relaxed);
            let last = r.sequences.get(&input.command.player).copied().unwrap_or(0);
            let staged_last = late
                .as_ref()
                .and_then(|batch| batch.sequences.get(&input.command.player).copied())
                .unwrap_or(0);
            if input.command.sequence <= last.max(staged_last) {
                self.counters
                    .duplicates
                    .fetch_add(1, AtomicOrdering::Relaxed);
                continue;
            }
            if input.target <= current {
                self.counters.late.fetch_add(1, AtomicOrdering::Relaxed);
                // A Tick that already left the rollback window can no longer be replayed.
                let staged_here = staged.get(&input.target).copied().unwrap_or(0);
                let existing = r
                    .history
                    .get(&input.target)
                    .map_or(0, |record| record.commands.len());
                if input.target <= finalized
                    || existing + staged_here >= self.config.max_commands_per_tick
                {
                    self.counters.rejected.fetch_add(1, AtomicOrdering::Relaxed);
                    continue;
                }
                staged.insert(input.target, staged_here + 1);
                match &mut late {
                    Some(batch) => {
                        batch.from = batch.from.min(input.target);
                        batch
                            .sequences
                            .entry(input.command.player)
                            .and_modify(|sequence| {
                                *sequence = (*sequence).max(input.command.sequence)
                            })
                            .or_insert(input.command.sequence);
                        batch.inputs.push(LateInput {
                            target: input.target,
                            command: input.command,
                        });
                    }
                    None => {
                        let player = input.command.player;
                        let sequence = input.command.sequence;
                        late = Some(LateBatch {
                            from: input.target,
                            inputs: vec![LateInput {
                                target: input.target,
                                command: input.command,
                            }],
                            sequences: HashMap::from([(player, sequence)]),
                        });
                    }
                }
            } else if r.pending.len() >= self.config.max_pending_commands {
                self.counters.rejected.fetch_add(1, AtomicOrdering::Relaxed);
            } else {
                r.sequences
                    .insert(input.command.player, input.command.sequence);
                r.order += 1;
                r.pending.push(Scheduled {
                    target: input.target,
                    order: r.order,
                    command: input.command,
                })
            }
        }
        late
    }
    async fn resimulate(
        &self,
        r: &mut Runtime<S::Command, S::Snapshot>,
        s: &mut S,
        late: LateBatch<S::Command>,
    ) -> Result<()> {
        let from = late.from;
        let through = self.current_tick();
        // The pre-rollback state that must survive a failed rollback.
        let pre = r
            .history
            .get(&through)
            .map(|record| record.snapshot.clone());
        let Some(base) = from.checked_sub(1) else {
            return self
                .rollback_failed(
                    r,
                    s,
                    pre,
                    false,
                    Error::InvalidConfig("rollback target".into()),
                )
                .await;
        };
        let Some(checkpoint) = r
            .history
            .get(&base)
            .map(|record| (record.snapshot.clone(), record.hash))
        else {
            return self
                .rollback_failed(
                    r,
                    s,
                    pre,
                    false,
                    Error::InvalidConfig("rollback window".into()),
                )
                .await;
        };
        match self.encode(&*s, &checkpoint.0) {
            Ok(bytes) if checkpoint.1.matches(&bytes) => {}
            _ => {
                return self
                    .rollback_failed(
                        r,
                        s,
                        pre,
                        false,
                        Error::InvalidFrame("checkpoint corrupted".into()),
                    )
                    .await;
            }
        }
        if let Err(error) = s.restore(self.tick(base), checkpoint.0).await {
            return self.rollback_failed(r, s, pre, true, error).await;
        }
        let restored = match s.snapshot(self.tick(base)).await {
            Ok(restored) => restored,
            Err(error) => return self.rollback_failed(r, s, pre, true, error).await,
        };
        let restored_ok = self
            .encode(&*s, &restored)
            .is_ok_and(|bytes| checkpoint.1.matches(&bytes));
        if !restored_ok {
            return self
                .rollback_failed(
                    r,
                    s,
                    pre,
                    true,
                    Error::InvalidFrame("restore mismatch".into()),
                )
                .await;
        }

        let mut additions: HashMap<u64, Vec<Command<S::Command>>> = HashMap::new();
        for input in late.inputs {
            additions
                .entry(input.target)
                .or_default()
                .push(input.command);
        }
        // Replay into a staging area. Tick history, subscriptions and
        // finalization stay untouched until the whole range succeeds, so no
        // intermediate snapshot can look like a confirmed Tick.
        let mut replayed = Vec::with_capacity((through - from + 1) as usize);
        for number in from..=through {
            let Some(record) = r.history.get(&number) else {
                return self
                    .rollback_failed(
                        r,
                        s,
                        pre,
                        true,
                        Error::InvalidConfig("rollback history".into()),
                    )
                    .await;
            };
            let mut commands = record.commands.clone();
            // Original commands previously applied successfully, so any failure
            // now means the simulation cannot reproduce its own history.
            for command in &commands {
                if let Err(error) = s.apply(command.clone()).await {
                    return self.rollback_failed(r, s, pre, true, error).await;
                }
            }
            // Newly arrived late commands follow punctual semantics: one the
            // simulation rejects is dropped and counted, not fatal.
            if let Some(extra) = additions.get(&number) {
                for command in extra {
                    match s.apply(command.clone()).await {
                        Ok(()) => {
                            self.counters.applied.fetch_add(1, AtomicOrdering::Relaxed);
                            commands.push(command.clone());
                        }
                        Err(_) => {
                            self.counters.rejected.fetch_add(1, AtomicOrdering::Relaxed);
                        }
                    }
                }
            }
            let tick = self.tick(number);
            if let Err(error) = s.step(tick).await {
                return self.rollback_failed(r, s, pre, true, error).await;
            }
            let (snapshot, hash) = match self.capture(s, tick).await {
                Ok(captured) => captured,
                Err(error) => return self.rollback_failed(r, s, pre, true, error).await,
            };
            replayed.push((number, commands, snapshot, hash));
        }

        for (number, commands, snapshot, hash) in replayed {
            if let Some(record) = r.history.get_mut(&number) {
                record.commands = commands;
                record.snapshot = snapshot;
                record.hash = hash;
            }
        }
        // Staged sequences become authoritative only now that the replay
        // committed, so a failed rollback cannot burn a player's sequence.
        // Never lower a sequence already advanced by a future-targeted input in
        // the same drain.
        for (player, sequence) in late.sequences {
            let entry = r.sequences.entry(player).or_insert(0);
            *entry = (*entry).max(sequence);
        }
        self.counters
            .rollbacks
            .fetch_add(1, AtomicOrdering::Relaxed);
        self.counters
            .resimulated
            .fetch_add(through - from + 1, AtomicOrdering::Relaxed);
        if let Some(o) = &self.observer
            && let Err(error) = o.rollback(from, through).await
        {
            self.counters
                .observer_errors
                .fetch_add(1, AtomicOrdering::Relaxed);
            tracing::warn!(room_id = %self.id, %error, "Realtime rollback observer failed");
        }
        // The corrected snapshots for the replayed range become confirmable now
        // that the rollback is complete.
        for number in from..=through {
            if !number.is_multiple_of(self.config.snapshot_interval) {
                continue;
            }
            let Some((snapshot, hash)) = r
                .history
                .get(&number)
                .map(|record| (record.snapshot.clone(), record.hash))
            else {
                continue;
            };
            self.publish_snapshot(self.tick(number), &snapshot, hash)
                .await;
        }
        if let Some(publisher) = &self.publisher {
            publisher.force_keyframe();
        }
        Ok(())
    }
    /// Emits one confirmed Tick snapshot to watchers, observers and the publisher.
    ///
    /// Rollback replays call this only after the whole range committed so a
    /// subscriber never observes an intermediate snapshot as confirmation.
    async fn publish_snapshot(&self, tick: Tick, snapshot: &S::Snapshot, hash: StateHash) {
        self.snapshots.send_replace(Some(snapshot.clone()));
        if let Some(o) = &self.observer
            && let Err(error) = o.snapshot(tick, snapshot, hash).await
        {
            self.counters
                .observer_errors
                .fetch_add(1, AtomicOrdering::Relaxed);
            tracing::warn!(room_id = %self.id, tick = tick.number, %error, "Realtime snapshot observer failed");
        }
        let Some(publisher) = &self.publisher else {
            return;
        };
        let publication = publisher.publish(Snapshot {
            room_id: self.id.clone(),
            tick: tick.number,
            elapsed: tick.elapsed,
            state: snapshot.clone(),
            state_hash: hash,
        });
        match tokio::time::timeout(self.config.publish_timeout, publication).await {
            Ok(Ok(())) => {
                self.counters
                    .published
                    .fetch_add(1, AtomicOrdering::Relaxed);
            }
            Ok(Err(error)) => {
                self.counters
                    .publication_errors
                    .fetch_add(1, AtomicOrdering::Relaxed);
                tracing::warn!(room_id = %self.id, tick = tick.number, %error, "Realtime snapshot publication failed");
            }
            Err(_) => {
                self.counters
                    .publication_errors
                    .fetch_add(1, AtomicOrdering::Relaxed);
            }
        }
    }
    /// Records a failed rollback and restores the pre-rollback state when possible.
    ///
    /// A failed rollback must never leave the simulation on a partially replayed
    /// Tick. When the pre-rollback snapshot is available it is restored and later
    /// Ticks continue from that intact state; otherwise the room is poisoned and
    /// every later [`Room::advance`] is refused.
    async fn rollback_failed(
        &self,
        r: &mut Runtime<S::Command, S::Snapshot>,
        s: &mut S,
        pre: Option<S::Snapshot>,
        mutated: bool,
        error: Error,
    ) -> Result<()> {
        self.counters
            .rollback_failures
            .fetch_add(1, AtomicOrdering::Relaxed);
        let restored = match (mutated, pre) {
            (false, _) => true,
            (true, Some(snapshot)) => s
                .restore(self.tick(self.current_tick()), snapshot)
                .await
                .is_ok(),
            (true, None) => false,
        };
        if !restored {
            // A partially replayed state is untrustworthy; refuse all further Ticks.
            r.poisoned = true;
        }
        Err(error)
    }
    async fn capture(&self, s: &S, tick: Tick) -> Result<(S::Snapshot, StateHash)> {
        let result = async {
            let snapshot = s.snapshot(tick).await?;
            let bytes = self.encode(s, &snapshot)?;
            Ok((snapshot, StateHash::digest(&bytes)))
        }
        .await;
        match result {
            Ok(value) => {
                self.counters
                    .snapshots
                    .fetch_add(1, AtomicOrdering::Relaxed);
                Ok(value)
            }
            Err(error) => {
                self.counters
                    .snapshot_errors
                    .fetch_add(1, AtomicOrdering::Relaxed);
                Err(error)
            }
        }
    }
    fn encode(&self, simulation: &S, snapshot: &S::Snapshot) -> Result<Vec<u8>> {
        let bytes = simulation.encode_snapshot(snapshot)?;
        if bytes.len() > self.config.max_snapshot_bytes {
            return Err(Error::InvalidFrame("snapshot too large".into()));
        }
        Ok(bytes)
    }
    fn tick(&self, number: u64) -> Tick {
        Tick {
            number,
            delta: self.delta,
            elapsed: self
                .delta
                .saturating_mul(u32::try_from(number).unwrap_or(u32::MAX)),
        }
    }
    pub fn stats(&self) -> RoomStats {
        RoomStats {
            current_tick: self.current_tick(),
            finalized_tick: self.finalized_tick(),
            ticks_completed: self.counters.ticks.load(AtomicOrdering::Relaxed),
            tick_failures: self.counters.tick_failures.load(AtomicOrdering::Relaxed),
            tick_duration_nanos: self.counters.tick_nanos.load(AtomicOrdering::Relaxed),
            max_tick_duration_nanos: self.counters.max_tick_nanos.load(AtomicOrdering::Relaxed),
            commands_accepted: self.counters.accepted.load(AtomicOrdering::Relaxed),
            commands_queue_full: self.counters.queue_full.load(AtomicOrdering::Relaxed),
            command_queue_depth: self
                .sender
                .max_capacity()
                .saturating_sub(self.sender.capacity()) as u64,
            commands_received: self.counters.received.load(AtomicOrdering::Relaxed),
            commands_applied: self.counters.applied.load(AtomicOrdering::Relaxed),
            commands_rejected: self.counters.rejected.load(AtomicOrdering::Relaxed),
            duplicates: self.counters.duplicates.load(AtomicOrdering::Relaxed),
            late_commands: self.counters.late.load(AtomicOrdering::Relaxed),
            snapshots_created: self.counters.snapshots.load(AtomicOrdering::Relaxed),
            snapshot_errors: self.counters.snapshot_errors.load(AtomicOrdering::Relaxed),
            publications_completed: self.counters.published.load(AtomicOrdering::Relaxed),
            publication_errors: self
                .counters
                .publication_errors
                .load(AtomicOrdering::Relaxed),
            observer_errors: self.counters.observer_errors.load(AtomicOrdering::Relaxed),
            rollbacks_completed: self.counters.rollbacks.load(AtomicOrdering::Relaxed),
            rollback_failures: self
                .counters
                .rollback_failures
                .load(AtomicOrdering::Relaxed),
            ticks_resimulated: self.counters.resimulated.load(AtomicOrdering::Relaxed),
            finalization_updates: self.counters.finalizations.load(AtomicOrdering::Relaxed),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::replay::{ReplayHeader, ReplayReader, ReplayRecord, ReplayWriter};
    #[derive(Clone, serde::Serialize, serde::Deserialize)]
    struct Add(i64);
    #[derive(Clone)]
    struct State {
        i: i64,
    }
    struct Sim(State);
    fn player_in(realm_id: u32, user_id: i64) -> PlayerKey {
        PlayerKey::new(1, realm_id, user_id).unwrap()
    }
    fn player(user_id: i64) -> PlayerKey {
        player_in(1, user_id)
    }
    #[async_trait]
    impl AuthoritativeSimulation for Sim {
        type Command = Add;
        type Snapshot = State;
        async fn apply(&mut self, c: Command<Add>) -> Result<()> {
            self.0.i += c.value.0;
            Ok(())
        }
        async fn step(&mut self, _: Tick) -> Result<()> {
            self.0.i += 1;
            Ok(())
        }
        async fn snapshot(&self, _: Tick) -> Result<State> {
            Ok(self.0.clone())
        }
        fn encode_snapshot(&self, snapshot: &State) -> Result<Vec<u8>> {
            Ok(snapshot.i.to_le_bytes().to_vec())
        }
        async fn restore(&mut self, _: Tick, s: State) -> Result<()> {
            self.0 = s;
            Ok(())
        }
    }
    #[tokio::test]
    async fn rolls_back_late_input() {
        let room = Room::new(
            "r",
            RoomConfig {
                input_delay_ticks: 0,
                rollback_window_ticks: 3,
                snapshot_interval: 1,
                ..Default::default()
            },
            Sim(State { i: 0 }),
        )
        .unwrap();
        room.try_submit_at(
            1,
            Command {
                player: player(1),
                sequence: 1,
                value: Add(2),
            },
        )
        .unwrap();
        room.advance().await.unwrap();
        room.advance().await.unwrap();
        room.try_submit_at(
            1,
            Command {
                player: player(2),
                sequence: 1,
                value: Add(5),
            },
        )
        .unwrap();
        room.advance().await.unwrap();
        assert_eq!(room.stats().rollbacks_completed, 1);
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, 10);
    }

    /// Records every observer callback in order for one room under test.
    #[derive(Default)]
    struct Recorder {
        events: std::sync::Mutex<Vec<RecorderEvent>>,
    }

    #[derive(Debug, Clone, PartialEq, Eq)]
    enum RecorderEvent {
        Snapshot(u64, i64),
        Rollback(u64, u64),
    }

    impl Recorder {
        fn push(&self, event: RecorderEvent) {
            self.events.lock().unwrap().push(event);
        }

        fn take(&self) -> Vec<RecorderEvent> {
            std::mem::take(&mut *self.events.lock().unwrap())
        }
    }

    #[async_trait]
    impl RoomObserver<Add, State> for Recorder {
        async fn snapshot(&self, tick: Tick, snapshot: &State, _hash: StateHash) -> Result<()> {
            self.push(RecorderEvent::Snapshot(tick.number, snapshot.i));
            Ok(())
        }

        async fn rollback(&self, from: u64, through: u64) -> Result<()> {
            self.push(RecorderEvent::Rollback(from, through));
            Ok(())
        }
    }

    fn recorder_room(recorder: Arc<Recorder>, config: RoomConfig) -> Room<Sim> {
        Room::with_observer(
            "r",
            config,
            Sim(State { i: 0 }),
            Some(recorder as Arc<dyn RoomObserver<Add, State>>),
        )
        .unwrap()
    }

    fn add(player_id: i64, sequence: u64, value: i64) -> Command<Add> {
        Command {
            player: player(player_id),
            sequence,
            value: Add(value),
        }
    }

    #[tokio::test]
    async fn rollback_reports_range_replays_cleanly_and_reemits_confirmations() {
        let recorder = Arc::new(Recorder::default());
        let room = recorder_room(
            recorder.clone(),
            RoomConfig {
                input_delay_ticks: 0,
                rollback_window_ticks: 4,
                snapshot_interval: 1,
                ..Default::default()
            },
        );

        // Advance three ticks, with one on-time command at tick one.
        room.try_submit_at(1, add(1, 1, 2)).unwrap();
        room.advance().await.unwrap();
        room.advance().await.unwrap();
        room.advance().await.unwrap();
        // tick 1 = 2 + 1 = 3, tick 2 = 4, tick 3 = 5.
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, 5);
        recorder.take();

        // A late command for tick two triggers a replay of ticks 2..=3.
        room.try_submit_at(2, add(2, 1, 5)).unwrap();
        room.advance().await.unwrap();
        // Replay from the tick-one checkpoint: tick 2 = 3 + 5 + 1 = 9,
        // tick 3 = 10, then the fresh tick four = 11.
        assert_eq!(room.current_tick(), 4);
        assert_eq!(room.stats().rollbacks_completed, 1);
        assert_eq!(room.stats().ticks_resimulated, 2);
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, 11);

        let events = recorder.take();
        let rollback = events
            .iter()
            .position(|event| *event == RecorderEvent::Rollback(2, 3))
            .expect("rollback range reported");
        // Every snapshot callback after the rollback belongs to confirmed Ticks
        // one at a time: 2, 3, then the fresh tick 4.
        assert_eq!(
            &events[rollback + 1..],
            &[
                RecorderEvent::Snapshot(2, 9),
                RecorderEvent::Snapshot(3, 10),
                RecorderEvent::Snapshot(4, 11),
            ]
        );
        // The replay snapshots are the corrected final states, never the stale
        // pre-rollback ones (which carried i = 4 and 5).
        assert!(
            !events[rollback + 1..].iter().any(|event| matches!(
                event,
                RecorderEvent::Snapshot(2, 4) | RecorderEvent::Snapshot(3, 5)
            )),
            "subscribers must not see stale intermediate snapshots"
        );
    }

    #[tokio::test]
    async fn rollback_matches_ordered_commit_of_the_same_commands() {
        async fn run(late: bool) -> i64 {
            let room = Room::new(
                "r",
                RoomConfig {
                    input_delay_ticks: 0,
                    rollback_window_ticks: 4,
                    snapshot_interval: 1,
                    ..Default::default()
                },
                Sim(State { i: 0 }),
            )
            .unwrap();
            room.try_submit_at(1, add(1, 1, 2)).unwrap();
            room.try_submit_at(2, add(2, 1, 3)).unwrap();
            if late {
                room.advance().await.unwrap();
                room.advance().await.unwrap();
                // Delivered after tick two already simulated.
                room.try_submit_at(2, add(3, 1, 4)).unwrap();
            } else {
                room.try_submit_at(2, add(3, 1, 4)).unwrap();
                room.advance().await.unwrap();
                room.advance().await.unwrap();
            }
            room.advance().await.unwrap();
            assert_eq!(room.stats().duplicates, 0);
            room.snapshots.borrow().as_ref().unwrap().i
        }

        let ordered = run(false).await;
        let rolled_back = run(true).await;
        assert_eq!(rolled_back, ordered);
        // tick1 = 2 + 1 = 3, tick2 = 3 + 3 + 4 + 1 = 11, tick3 = 12.
        assert_eq!(rolled_back, 12);
    }

    #[tokio::test]
    async fn duplicate_late_sequence_is_applied_once() {
        let room = Room::new(
            "r",
            RoomConfig {
                input_delay_ticks: 0,
                rollback_window_ticks: 4,
                snapshot_interval: 1,
                ..Default::default()
            },
            Sim(State { i: 0 }),
        )
        .unwrap();
        room.advance().await.unwrap();
        room.advance().await.unwrap();
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, 2);

        // Same player and sequence delivered twice in one drain: only the first
        // is staged for replay.
        room.try_submit_at(1, add(7, 9, 5)).unwrap();
        room.try_submit_at(1, add(7, 9, 5)).unwrap();
        room.advance().await.unwrap();
        assert_eq!(room.stats().rollbacks_completed, 1);
        assert_eq!(room.stats().duplicates, 1);
        // tick1 = 1 + 5 = 6, tick2 = 7, tick3 = 8: the input applied exactly once.
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, 8);

        // A redundant copy arriving on a later advance is also ignored.
        room.try_submit_at(1, add(7, 9, 5)).unwrap();
        room.advance().await.unwrap();
        assert_eq!(room.stats().rollbacks_completed, 1);
        assert_eq!(room.stats().duplicates, 2);
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, 9);
    }

    struct FlakySim {
        state: State,
        remaining_failures: Arc<std::sync::atomic::AtomicUsize>,
    }

    #[async_trait]
    impl AuthoritativeSimulation for FlakySim {
        type Command = Add;
        type Snapshot = State;
        async fn apply(&mut self, c: Command<Add>) -> Result<()> {
            self.state.i += c.value.0;
            Ok(())
        }
        async fn step(&mut self, _: Tick) -> Result<()> {
            self.state.i += 1;
            Ok(())
        }
        async fn snapshot(&self, _: Tick) -> Result<State> {
            Ok(self.state.clone())
        }
        fn encode_snapshot(&self, snapshot: &State) -> Result<Vec<u8>> {
            Ok(snapshot.i.to_le_bytes().to_vec())
        }
        async fn restore(&mut self, _: Tick, snapshot: State) -> Result<()> {
            if self
                .remaining_failures
                .fetch_update(
                    std::sync::atomic::Ordering::Relaxed,
                    std::sync::atomic::Ordering::Relaxed,
                    |remaining| remaining.checked_sub(1),
                )
                .is_ok()
            {
                // Leave a distinctly corrupted value behind so a room that kept
                // going would be visibly wrong.
                self.state.i = -999;
                return Err(Error::Unavailable);
            }
            self.state = snapshot;
            Ok(())
        }
    }

    fn flaky_room(failures: usize) -> Room<FlakySim> {
        Room::new(
            "r",
            RoomConfig {
                input_delay_ticks: 0,
                rollback_window_ticks: 4,
                snapshot_interval: 1,
                ..Default::default()
            },
            FlakySim {
                state: State { i: 0 },
                remaining_failures: Arc::new(std::sync::atomic::AtomicUsize::new(failures)),
            },
        )
        .unwrap()
    }

    #[tokio::test]
    async fn rollback_failure_preserves_state_and_counts_without_corrupting_later_ticks() {
        // The checkpoint restore fails once; the room can still restore the
        // pre-rollback snapshot and must continue from that intact state.
        let room = flaky_room(1);
        room.advance().await.unwrap();
        room.advance().await.unwrap();
        let before = room.snapshots.borrow().as_ref().unwrap().i;
        assert_eq!(before, 2);

        room.try_submit_at(1, add(1, 1, 5)).unwrap();
        assert!(room.advance().await.is_err());
        assert_eq!(room.stats().rollback_failures, 1);
        assert_eq!(room.stats().rollbacks_completed, 0);
        assert_eq!(room.stats().current_tick, 2);
        // Subscribers keep the last confirmed snapshot of the intact state.
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, before);

        // The next tick continues from the preserved state, not from -999.
        room.advance().await.unwrap();
        assert_eq!(room.stats().current_tick, 3);
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, before + 1);
        assert_eq!(room.stats().rollback_failures, 1);
    }

    #[tokio::test]
    async fn unrecoverable_rollback_failure_stops_further_ticks() {
        let room = flaky_room(usize::MAX);
        room.advance().await.unwrap();
        room.advance().await.unwrap();
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, 2);

        room.try_submit_at(1, add(1, 1, 5)).unwrap();
        assert!(room.advance().await.is_err());
        assert_eq!(room.stats().rollback_failures, 1);

        // Without a trustworthy restore the room refuses every later tick.
        assert!(room.advance().await.is_err());
        assert_eq!(room.stats().current_tick, 2);
        assert_eq!(room.stats().rollback_failures, 1);
    }
    #[tokio::test]
    async fn finalization_rejects_old_input() {
        let room = Room::new(
            "r",
            RoomConfig {
                rollback_window_ticks: 1,
                ..Default::default()
            },
            Sim(State { i: 0 }),
        )
        .unwrap();
        room.advance().await.unwrap();
        room.advance().await.unwrap();
        assert_eq!(room.finalized_tick(), 1);
        assert!(
            room.try_submit_at(
                1,
                Command {
                    player: player(1),
                    sequence: 1,
                    value: Add(1)
                }
            )
            .is_err()
        );
    }

    struct FailingPublisher;

    #[async_trait]
    impl SnapshotPublisher<State> for FailingPublisher {
        async fn publish(&self, _snapshot: Snapshot<State>) -> Result<()> {
            Err(Error::Unavailable)
        }
    }

    #[tokio::test]
    async fn publisher_failure_is_isolated_and_counted() {
        let room = Room::new(
            "r",
            RoomConfig {
                snapshot_interval: 1,
                ..Default::default()
            },
            Sim(State { i: 0 }),
        )
        .unwrap()
        .with_publisher(Arc::new(FailingPublisher));
        room.advance().await.unwrap();
        assert_eq!(room.current_tick(), 1);
        assert_eq!(room.stats().publication_errors, 1);
    }

    #[tokio::test]
    async fn equal_user_ids_in_different_realms_have_independent_sequences() {
        let room = Room::new(
            "cross-realm",
            RoomConfig {
                snapshot_interval: 1,
                ..RoomConfig::default()
            },
            Sim(State { i: 0 }),
        )
        .unwrap();
        room.try_submit_at(
            1,
            Command {
                player: player_in(1, 42),
                sequence: 1,
                value: Add(2),
            },
        )
        .unwrap();
        room.try_submit_at(
            1,
            Command {
                player: player_in(2, 42),
                sequence: 1,
                value: Add(3),
            },
        )
        .unwrap();
        room.advance().await.unwrap();
        assert_eq!(room.snapshots.borrow().as_ref().unwrap().i, 6);
        assert_eq!(room.stats().duplicates, 0);
    }

    #[tokio::test]
    async fn rejects_commands_beyond_the_scheduler_capacity() {
        let room = Room::new(
            "bounded",
            RoomConfig {
                input_delay_ticks: 0,
                max_pending_commands: 2,
                ..RoomConfig::default()
            },
            Sim(State { i: 0 }),
        )
        .unwrap();
        for user_id in 1..=3 {
            room.try_submit_at(
                2,
                Command {
                    player: player(user_id),
                    sequence: 1,
                    value: Add(1),
                },
            )
            .unwrap();
        }
        room.advance().await.unwrap();
        assert_eq!(room.stats().commands_rejected, 1);
    }

    #[tokio::test]
    async fn replay_player_drives_and_verifies_fresh_room() {
        let header = ReplayHeader {
            room_id: "replay-room".into(),
            tick_rate: 30,
            input_delay_ticks: 0,
            rollback_window_ticks: 0,
            created_unix_ms: 1,
            metadata: serde_json::Value::Null,
        };
        let canonical = 3_i64.to_le_bytes().to_vec();
        let hash = *StateHash::digest(&canonical).as_bytes();
        let mut writer = ReplayWriter::new(Vec::new(), &header).unwrap();
        writer
            .record(&ReplayRecord::Command {
                tick: 1,
                player: player(1),
                sequence: 1,
                command: Add(2),
            })
            .unwrap();
        writer
            .record::<Add>(&ReplayRecord::Tick { tick: 1 })
            .unwrap();
        writer
            .record::<Add>(&ReplayRecord::Checkpoint {
                tick: 1,
                state: canonical,
                state_hash: hash,
            })
            .unwrap();
        let bytes = writer.finish().unwrap();
        let mut reader = ReplayReader::new(bytes.as_slice()).unwrap();
        let room = Room::new(
            "replay-room",
            RoomConfig {
                input_delay_ticks: 0,
                rollback_window_ticks: 0,
                ..Default::default()
            },
            Sim(State { i: 0 }),
        )
        .unwrap();
        let stats = play_replay::<_, Add, _>(&mut reader, &room).await.unwrap();
        assert_eq!(stats.commands_submitted, 1);
        assert_eq!(stats.checkpoints_verified, 1);
    }
}
