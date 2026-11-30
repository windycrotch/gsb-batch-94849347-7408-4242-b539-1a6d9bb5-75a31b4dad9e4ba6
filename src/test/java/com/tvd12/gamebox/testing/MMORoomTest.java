package com.tvd12.gamebox.testing;

import com.tvd12.gamebox.entity.MMOPlayer;
import com.tvd12.gamebox.entity.MMORoom;
import com.tvd12.gamebox.exception.MaxPlayerException;
import com.tvd12.gamebox.handler.MMORoomUpdatedHandler;
import com.tvd12.gamebox.math.Vec3;
import com.tvd12.test.assertion.Asserts;
import com.tvd12.test.performance.Performance;
import com.tvd12.test.reflect.FieldUtil;
import com.tvd12.test.util.RandomUtil;
import org.testng.Assert;
import org.testng.annotations.Test;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.HashSet;
import java.util.List;
import java.util.Map;
import java.util.Random;
import java.util.Set;

import static org.mockito.Mockito.*;

public class MMORoomTest {

    public static void main(String[] args) {
        MMORoom room = MMORoom.builder()
            .maxPlayer(800)
            .distanceOfInterest(RandomUtil.randomSmallDouble())
            .name("room")
            .build();
        for (int i = 0 ; i < room.getMaxPlayer() ; ++i) {
            MMOPlayer player = new MMOPlayer("player" + i);
            player.setPosition(
                new Vec3(
                    RandomUtil.randomFloat(),
                    RandomUtil.randomFloat(),
                    RandomUtil.randomFloat()
                )
            );
            room.addPlayer(player);
        }
        long elapsedTime = Performance.create()
            .loop(1)
            .test(room::update)
            .getTime();
        System.out.println("elapsed time: " + elapsedTime);
    }

    @SuppressWarnings("unchecked")
    @Test
    public void updateMMORoomTest() {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(RandomUtil.randomSmallDouble())
            .name("room")
            .build();

        MMOPlayer player1 = new MMOPlayer("player1");
        player1.setPosition(new Vec3(0, 0, 0));
        room.addPlayer(player1);

        MMOPlayer player2 = new MMOPlayer("player2");
        player2.setPosition(new Vec3(1, 1, 1));
        room.addPlayer(player2);

        MMOPlayer player3 = new MMOPlayer("player3");
        player3.setPosition(new Vec3(2, 2, 2));
        room.addPlayer(player3);

        // when
        room.update();

        // then
        List<String> buffer1 = new ArrayList<>();
        List<String> buffer2 = new ArrayList<>();
        List<String> buffer3 = new ArrayList<>();

        player1.getNearbyPlayerNames(buffer1);
        player2.getNearbyPlayerNames(buffer2);
        player3.getNearbyPlayerNames(buffer3);

        List<String> expectedNearbyPlayerNames1 =
            new ArrayList<>(((Map<String, MMOPlayer>) FieldUtil.getFieldValue(player1, "nearbyPlayers"))
                .keySet());
        List<String> expectedNearbyPlayerNames2 =
            new ArrayList<>(((Map<String, MMOPlayer>) FieldUtil.getFieldValue(player2, "nearbyPlayers"))
                .keySet());
        List<String> expectedNearbyPlayerNames3 =
            new ArrayList<>(((Map<String, MMOPlayer>) FieldUtil.getFieldValue(player3, "nearbyPlayers"))
                .keySet());

        Asserts.assertEquals(buffer1, expectedNearbyPlayerNames1);
        Asserts.assertEquals(buffer2, expectedNearbyPlayerNames2);
        Asserts.assertEquals(buffer3, expectedNearbyPlayerNames3);
    }

    @Test
    public void addRoomUpdatedHandlerTest() {
        // given
        A aInstance1 = mock(A.class);
        A aInstance2 = mock(A.class);

        MMORoom room = MMORoom.builder()
            .name("room")
            .distanceOfInterest(RandomUtil.randomSmallDouble())
            .addRoomUpdatedHandler(aInstance1)
            .addRoomUpdatedHandler(aInstance2)
            .build();

        List<MMOPlayer> players = FieldUtil.getFieldValue(room, "playerBuffer");

        // when
        room.update();

        try {
            Thread.sleep(1000);
        } catch (InterruptedException e) {
            e.printStackTrace();
        }

        room.update();

        // then
        verify(aInstance1, times(2)).onRoomUpdated(room, players);
        verify(aInstance2, times(2)).onRoomUpdated(room, players);
    }

    @Test
    public void maxPlayerTest() {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(RandomUtil.randomSmallDouble())
            .maxPlayer(2)
            .name("room")
            .build();

        // when
        MMOPlayer player1 = new MMOPlayer("player1");
        room.addPlayer(player1);

        MMOPlayer player2 = new MMOPlayer("player2");
        room.addPlayer(player2);

        MMOPlayer player3 = new MMOPlayer("player3");
        Throwable e = Asserts.assertThrows(() -> room.addPlayer(player3));

        // then
        Asserts.assertEquals(MaxPlayerException.class.toString(), e.getClass().toString());
    }

    public static class A implements MMORoomUpdatedHandler {
        @Override
        public void onRoomUpdated(MMORoom room, List<MMOPlayer> players) {}
    }

    @Test
    public void updateWithNonInterestPlayerTest() {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(5)
            .name("room")
            .build();
        MMOPlayer observer = new MMOPlayer("observer");
        observer.setPosition(new Vec3(0, 0, 0));
        room.addPlayer(observer);
        MMOPlayer item = new MMOPlayer("item", false);
        item.setPosition(new Vec3(1, 1, 1));
        room.addPlayer(item);

        // when
        room.update();

        // then
        List<String> observerNearbyNames = observer.getNearbyPlayerNames();
        observerNearbyNames.sort(String::compareTo);
        Asserts.assertEquals(observerNearbyNames, Arrays.asList("item", "observer"), false);
        Asserts.assertEquals(item.getNearbyPlayerCount(), 0);
    }

    @Test
    public void removePlayerDetachesAllNeighborLinksTest() {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(50)
            .name("room")
            .build();
        MMOPlayer player1 = new MMOPlayer("player1");
        MMOPlayer player2 = new MMOPlayer("player2");
        player1.setPosition(new Vec3(0, 0, 0));
        player2.setPosition(new Vec3(1, 0, 0));
        room.addPlayer(player1);
        room.addPlayer(player2);
        room.update();

        // when
        room.removePlayer(player2);

        // then
        Assert.assertEquals(
            new java.util.HashSet<>(player1.getNearbyPlayerNames()),
            new HashSet<>(Collections.singletonList("player1"))
        );
        Asserts.assertEquals(player2.getNearbyPlayerCount(), 0);
    }

    @Test
    public void removedPlayerIsNotResurrectedByConcurrentUpdateTest() throws Exception {
        // given: a room whose refresh can be paused after the snapshot is taken
        java.util.concurrent.CountDownLatch enteredRefresh =
            new java.util.concurrent.CountDownLatch(1);
        java.util.concurrent.CountDownLatch allowRefresh =
            new java.util.concurrent.CountDownLatch(1);
        MMORoom.Builder builder = (MMORoom.Builder) MMORoom.builder()
            .distanceOfInterest(50)
            .maxPlayer(100)
            .name("paused-room");
        builder.build();
        MMORoom room = new MMORoom(builder) {
            @Override
            protected void updatePlayers() {
                enteredRefresh.countDown();
                try {
                    allowRefresh.await();
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                    return;
                }
                super.updatePlayers();
            }
        };
        MMOPlayer observer = new MMOPlayer("observer");
        MMOPlayer victim = new MMOPlayer("victim");
        observer.setPosition(new Vec3(0, 0, 0));
        victim.setPosition(new Vec3(1, 0, 0));
        room.addPlayer(observer);
        room.addPlayer(victim);

        // when: the tick thread snapshots both players, then the victim is removed
        Thread tickThread = new Thread(room::update);
        tickThread.start();
        enteredRefresh.await();
        // The removal must block while the refresh is in flight (same monitor), so the
        // removed player can never be written back into the observer's nearby list.
        java.util.concurrent.CountDownLatch removalReturned =
            new java.util.concurrent.CountDownLatch(1);
        Thread remover = new Thread(() -> {
            room.removePlayer(victim);
            removalReturned.countDown();
        });
        remover.start();
        Assert.assertFalse(
            removalReturned.await(200, java.util.concurrent.TimeUnit.MILLISECONDS),
            "removePlayer must wait for the in-flight room update to finish"
        );
        allowRefresh.countDown();
        tickThread.join();
        remover.join();
        Assert.assertTrue(
            removalReturned.await(1, java.util.concurrent.TimeUnit.SECONDS),
            "removePlayer must complete once the refresh finishes"
        );

        // then: the removed player can never be resurrected into any nearby list
        Asserts.assertFalse(room.getPlayerManager().containsPlayer("victim"));
        Assert.assertEquals(
            new HashSet<>(observer.getNearbyPlayerNames()),
            new HashSet<>(Collections.singletonList("observer"))
        );
    }

    @Test
    public void concurrentUpdateAndRemoveKeepsNoStaleNeighborsTest() throws Exception {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(50)
            .maxPlayer(10000)
            .name("concurrent-room")
            .build();
        int playerCount = 80;
        List<MMOPlayer> players = new ArrayList<>();
        for (int i = 0; i < playerCount; ++i) {
            MMOPlayer player = new MMOPlayer("player" + i);
            player.setPosition(new Vec3(i % 10, i / 10, 0));
            room.addPlayer(player);
            players.add(player);
        }
        java.util.concurrent.atomic.AtomicBoolean stop =
            new java.util.concurrent.atomic.AtomicBoolean(false);
        java.util.concurrent.atomic.AtomicReference<Throwable> error =
            new java.util.concurrent.atomic.AtomicReference<>();
        java.util.concurrent.CountDownLatch start =
            new java.util.concurrent.CountDownLatch(1);
        java.util.concurrent.ExecutorService executor =
            java.util.concurrent.Executors.newFixedThreadPool(5);

        // tick thread
        executor.execute(() -> {
            try {
                start.await();
            } catch (InterruptedException e) {
                return;
            }
            while (!stop.get()) {
                try {
                    room.update();
                } catch (Throwable t) {
                    error.compareAndSet(null, t);
                    stop.set(true);
                }
            }
        });
        // mover / remover threads
        for (int w = 0; w < 4; ++w) {
            final int seed = w;
            executor.execute(() -> {
                try {
                    start.await();
                } catch (InterruptedException e) {
                    return;
                }
                Random random = new Random(seed + 1);
                int iterations = 0;
                while (!stop.get() && iterations++ < 5000) {
                    MMOPlayer player = players.get(random.nextInt(playerCount));
                    player.setPosition(new Vec3(random.nextInt(10), random.nextInt(10), 0));
                    if (random.nextInt(12) == 0) {
                        room.removePlayer(player);
                        Thread.yield();
                        room.addPlayer(player);
                    }
                }
            });
        }

        // when
        start.countDown();
        Thread.sleep(1500);
        stop.set(true);
        executor.shutdown();
        Assert.assertTrue(
            executor.awaitTermination(10, java.util.concurrent.TimeUnit.SECONDS),
            "all worker threads must terminate without deadlock"
        );
        Asserts.assertNull(error.get());

        // then: no nearby list references a player that is no longer in the room
        room.update();
        Set<String> managedNames = new HashSet<>();
        for (Object name : room.getPlayerManager().getPlayerNames()) {
            managedNames.add((String) name);
        }
        for (MMOPlayer player : players) {
            for (String nearbyName : player.getNearbyPlayerNames()) {
                Assert.assertTrue(
                    managedNames.contains(nearbyName),
                    "stale nearby player " + nearbyName + " found in a nearby list"
                );
            }
        }
    }

    @Test
    public void clearRoomLeavesAllNearbyListsEmptyTest() {
        // given
        MMORoom room = MMORoom.builder()
            .distanceOfInterest(50)
            .maxPlayer(100)
            .name("room")
            .build();
        List<MMOPlayer> players = new ArrayList<>();
        for (int i = 0; i < 10; ++i) {
            MMOPlayer player = new MMOPlayer("player" + i);
            player.setPosition(new Vec3(i, 0, 0));
            room.addPlayer(player);
            players.add(player);
        }
        room.update();

        // when
        for (MMOPlayer player : players) {
            room.removePlayer(player);
        }

        // then
        Asserts.assertTrue(room.isEmpty());
        for (MMOPlayer player : players) {
            Asserts.assertEquals(player.getNearbyPlayerCount(), 0);
        }
    }
}
