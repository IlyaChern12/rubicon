package com.github.ilyachern12.billing;

import java.sql.SQLException;
import java.time.Duration;
import java.util.concurrent.TimeUnit;
import org.redisson.api.RLock;
import org.redisson.api.RedissonClient;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.dao.EmptyResultDataAccessException;
import org.springframework.jdbc.core.JdbcTemplate;
import org.springframework.stereotype.Service;
import org.springframework.transaction.support.TransactionTemplate;

/** Acquire lock:account:{id}, read the balance, pause, write balance-amount, release. */
@Service
class DebitService {
    private static final Logger log = LoggerFactory.getLogger(DebitService.class);

    private final RedissonClient redisson;
    private final JdbcTemplate jdbc;
    private final TransactionTemplate tx;
    private final PauseSampler sampler;
    private final Settings settings;

    DebitService(RedissonClient redisson, JdbcTemplate jdbc, TransactionTemplate tx, PauseSampler sampler, Settings settings) {
        this.redisson = redisson;
        this.jdbc = jdbc;
        this.tx = tx;
        this.sampler = sampler;
        this.settings = settings;
    }

    record Result(String instance, long account, String lockKey, long balanceBefore, long balanceAfter,
                  long amount, long pausedMs, boolean lockHeldAtRelease) {
    }

    static final class DebitException extends RuntimeException {
        final String code;
        final int status;
        final transient Result partial;

        DebitException(int status, String code, String message, Result partial, Throwable cause) {
            super(message, cause);
            this.status = status;
            this.code = code;
            this.partial = partial;
        }
    }

    static String lockKey(long account) {
        return "lock:account:" + account;
    }

    Result debit(long account, long amount, Duration pauseOverride) throws InterruptedException {
        String key = lockKey(account);
        RLock lock = redisson.getLock(key);
        long waitMs = settings.lockWait().toMillis();
        // Without a lease Redisson starts the watchdog, which keeps renewing
        // the lock while the JVM runs; a programmatic sleep then never loses it.
        boolean acquired = settings.watchdog()
                ? lock.tryLock(waitMs, TimeUnit.MILLISECONDS)
                : lock.tryLock(waitMs, settings.lockTtl().toMillis(), TimeUnit.MILLISECONDS);
        Result partial = new Result(settings.instance(), account, key, 0, 0, amount, 0, false);
        if (!acquired) {
            throw new DebitException(503, "lock_timeout", "lock " + key + " not acquired", partial, null);
        }
        long before = 0;
        long paused = 0;
        boolean written = false;
        try {
            try {
                before = jdbc.queryForObject("SELECT balance FROM accounts WHERE id = ?", Long.class, account);
            } catch (EmptyResultDataAccessException e) {
                throw new DebitException(404, "unknown_account", "unknown account " + account, partial, e);
            }
            if (before < amount) {
                throw new DebitException(409, "insufficient_funds", "balance " + before + " is below " + amount,
                        new Result(settings.instance(), account, key, before, before, amount, 0, true), null);
            }
            paused = pause(key, pauseOverride);
            long after = before - amount;
            try {
                tx.executeWithoutResult(status -> {
                    jdbc.update("UPDATE accounts SET balance = ? WHERE id = ?", after, account);
                    jdbc.update("INSERT INTO orders (account_id, amount) VALUES (?, ?)", account, amount);
                });
            } catch (RuntimeException e) {
                Result r = new Result(settings.instance(), account, key, before, before, amount, paused, false);
                if (isSerializationFailure(e)) {
                    throw new DebitException(409, "write_rejected", rootMessage(e), r, e);
                }
                throw new DebitException(500, "internal", rootMessage(e), r, e);
            }
            written = true;
            log.atInfo().setMessage("debited").addKeyValue("account", account)
                    .addKeyValue("balance_before", before).addKeyValue("amount", amount).log();
            return new Result(settings.instance(), account, key, before, after, amount, paused, release(lock, key));
        } finally {
            if (!written) {
                release(lock, key);
            }
        }
    }

    private long pause(String key, Duration override) throws InterruptedException {
        Duration planned = override != null ? override : sampler.next();
        if (planned.isZero() || planned.isNegative()) {
            return 0;
        }
        long start = System.nanoTime();
        Thread.sleep(planned);
        long actualMs = (System.nanoTime() - start) / 1_000_000;
        // Same fields as the Go services' "pause" record.
        log.atInfo().setMessage("pause")
                .addKeyValue("lock_key", key)
                .addKeyValue("source", override != null ? "request" : "sampled")
                .addKeyValue("planned_ms", planned.toMillis())
                .addKeyValue("duration_ms", actualMs)
                .log();
        return actualMs;
    }

    /** Releases the lock if it is still ours and reports whether it was. */
    private boolean release(RLock lock, String key) {
        try {
            if (lock.isHeldByCurrentThread()) {
                lock.unlock();
                return true;
            }
        } catch (RuntimeException e) {
            log.atWarn().setMessage("unlock failed").addKeyValue("lock_key", key).setCause(e).log();
            return false;
        }
        log.atWarn().setMessage("lock lost before release").addKeyValue("lock_key", key).log();
        return false;
    }

    static boolean isSerializationFailure(Throwable e) {
        for (Throwable t = e; t != null; t = t.getCause()) {
            if (t instanceof SQLException sql && "40001".equals(sql.getSQLState())) {
                return true;
            }
        }
        return false;
    }

    private static String rootMessage(Throwable e) {
        Throwable t = e;
        while (t.getCause() != null) {
            t = t.getCause();
        }
        return t.getMessage();
    }
}
