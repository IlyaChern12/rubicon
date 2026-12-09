package com.github.ilyachern12.billing;

import java.net.InetAddress;
import java.net.UnknownHostException;
import javax.sql.DataSource;
import org.redisson.Redisson;
import org.redisson.api.RedissonClient;
import org.redisson.config.Config;
import org.springframework.boot.SpringApplication;
import org.springframework.boot.autoconfigure.SpringBootApplication;
import org.springframework.boot.jdbc.DataSourceBuilder;
import org.springframework.context.annotation.Bean;

/**
 * Debits an account under a Redisson lock. Like the Go services it trusts the
 * lock and knows nothing about Rubicon: only REDIS_ADDR and DATABASE_URL
 * change between a baseline run and a run through the gateway.
 */
@SpringBootApplication
public class BillingApplication {

    public static void main(String[] args) {
        SpringApplication.run(BillingApplication.class, args);
    }

    @Bean
    Settings settings() throws UnknownHostException {
        return Settings.fromEnv(Env.system(), InetAddress.getLocalHost().getHostName());
    }

    @Bean
    PauseSampler pauseSampler(Settings settings) {
        return new PauseSampler(settings.pause());
    }

    @Bean
    DataSource dataSource(Settings settings) {
        return DataSourceBuilder.create()
                .url(settings.jdbcUrl())
                .username(settings.dbUser())
                .password(settings.dbPassword())
                .build();
    }

    @Bean(destroyMethod = "shutdown")
    RedissonClient redisson(Settings settings) {
        Config config = new Config();
        // The watchdog renews a lock taken without a lease every third of this
        // timeout; tying it to LOCK_TTL keeps both modes comparable.
        config.setLockWatchdogTimeout(settings.lockTtl().toMillis());
        var server = config.useSingleServer()
                .setAddress("redis://" + settings.redisAddr())
                .setConnectionMinimumIdleSize(2)
                .setConnectionPoolSize(8)
                .setSubscriptionConnectionMinimumIdleSize(1)
                .setSubscriptionConnectionPoolSize(4);
        if (!settings.redisUser().isEmpty()) {
            server.setUsername(settings.redisUser());
        }
        if (!settings.redisPassword().isEmpty()) {
            server.setPassword(settings.redisPassword());
        }
        return Redisson.create(config);
    }
}
