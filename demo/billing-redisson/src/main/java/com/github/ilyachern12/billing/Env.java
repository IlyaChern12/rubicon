package com.github.ilyachern12.billing;

import java.time.Duration;
import java.util.Map;

/** Typed view of the environment; tests pass a map instead of System.getenv(). */
record Env(Map<String, String> vars) {
    static Env system() {
        return new Env(System.getenv());
    }

    boolean has(String key) {
        String v = vars.get(key);
        return v != null && !v.isBlank();
    }

    String get(String key, String def) {
        return has(key) ? vars.get(key).trim() : def;
    }

    String require(String key) {
        if (!has(key)) {
            throw new IllegalStateException(key + " is required");
        }
        return vars.get(key).trim();
    }

    Duration duration(String key, Duration def) {
        return has(key) ? Durations.parse(vars.get(key)) : def;
    }

    boolean bool(String key, boolean def) {
        return has(key) ? Boolean.parseBoolean(vars.get(key).trim()) : def;
    }
}
