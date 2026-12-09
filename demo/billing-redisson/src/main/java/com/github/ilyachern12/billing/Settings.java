package com.github.ilyachern12.billing;

import java.net.URI;
import java.net.URLDecoder;
import java.nio.charset.StandardCharsets;
import java.time.Duration;

/**
 * Settings of the service, read from the same variables as the Go services.
 * DATABASE_URL is a postgres:// URL and is turned into a JDBC URL here, so the
 * compose file describes all services the same way.
 */
record Settings(String instance, String redisAddr, String redisUser, String redisPassword,
                String jdbcUrl, String dbUser, String dbPassword,
                Duration lockTtl, Duration lockWait, boolean watchdog, PauseSampler.Config pause) {

    static Settings fromEnv(Env env, String hostname) {
        URI db = URI.create(env.require("DATABASE_URL"));
        if (!"postgres".equals(db.getScheme()) && !"postgresql".equals(db.getScheme())) {
            throw new IllegalArgumentException("DATABASE_URL must be a postgres:// URL");
        }
        String user = "";
        String password = "";
        if (db.getRawUserInfo() != null) {
            String[] parts = db.getRawUserInfo().split(":", 2);
            user = decode(parts[0]);
            password = parts.length > 1 ? decode(parts[1]) : "";
        }
        int port = db.getPort() > 0 ? db.getPort() : 5432;
        String query = db.getRawQuery() == null ? "" : "?" + db.getRawQuery();
        String jdbc = "jdbc:postgresql://" + db.getHost() + ":" + port + db.getRawPath() + query;
        return new Settings(
                env.get("INSTANCE_ID", hostname),
                env.require("REDIS_ADDR"),
                env.get("REDIS_USERNAME", ""),
                env.get("REDIS_PASSWORD", ""),
                jdbc, user, password,
                env.duration("LOCK_TTL", Duration.ofSeconds(30)),
                env.duration("LOCK_WAIT", Duration.ofSeconds(45)),
                env.bool("REDISSON_WATCHDOG", false),
                PauseSampler.Config.fromEnv(env));
    }

    private static String decode(String s) {
        return URLDecoder.decode(s, StandardCharsets.UTF_8);
    }
}
