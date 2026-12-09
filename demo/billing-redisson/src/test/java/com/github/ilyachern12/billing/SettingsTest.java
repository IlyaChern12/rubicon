package com.github.ilyachern12.billing;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertFalse;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.sql.SQLException;
import java.time.Duration;
import java.util.Map;
import org.junit.jupiter.api.Test;
import org.springframework.dao.CannotAcquireLockException;

class SettingsTest {

    @Test
    void databaseUrlBecomesJdbc() {
        Settings s = Settings.fromEnv(new Env(Map.of(
                "DATABASE_URL", "postgres://app_billing:p%40ss@toxiproxy:5432/demo?sslmode=disable",
                "REDIS_ADDR", "toxiproxy:6379",
                "LOCK_TTL", "5s",
                "REDISSON_WATCHDOG", "true")), "host-1");
        assertEquals("jdbc:postgresql://toxiproxy:5432/demo?sslmode=disable", s.jdbcUrl());
        assertEquals("app_billing", s.dbUser());
        assertEquals("p@ss", s.dbPassword());
        assertEquals("host-1", s.instance());
        assertEquals(Duration.ofSeconds(5), s.lockTtl());
        assertEquals(Duration.ofSeconds(45), s.lockWait());
        assertTrue(s.watchdog());
    }

    @Test
    void requiredVariables() {
        assertThrows(IllegalStateException.class, () -> Settings.fromEnv(new Env(Map.of()), "h"));
        assertThrows(IllegalArgumentException.class, () -> Settings.fromEnv(new Env(Map.of(
                "DATABASE_URL", "mysql://x/y", "REDIS_ADDR", "r:6379")), "h"));
    }

    @Test
    void goDurations() {
        assertEquals(Duration.ofMillis(1500), Durations.parse("1.5s"));
        assertEquals(Duration.ofSeconds(90), Durations.parse("1m30s"));
        assertEquals(Duration.ofMillis(250), Durations.parse("250ms"));
        assertEquals(Duration.ZERO, Durations.parse("0"));
        assertEquals(Duration.ZERO, Durations.parse("0s"));
        assertThrows(IllegalArgumentException.class, () -> Durations.parse("soon"));
        assertThrows(IllegalArgumentException.class, () -> Durations.parse("5s later"));
    }

    @Test
    void serializationFailureDetection() {
        var rejected = new CannotAcquireLockException("tx", new SQLException("rubicon: stale epoch", "40001"));
        assertTrue(DebitService.isSerializationFailure(rejected));
        assertFalse(DebitService.isSerializationFailure(new RuntimeException(new SQLException("dup", "23505"))));
    }
}
