package com.github.ilyachern12.billing;

import java.time.Duration;
import java.util.Locale;
import java.util.SplittableRandom;

/**
 * Draws the pause inserted between reading the balance and writing it back.
 * Mirrors demo/internal/pause of the Go services: same distributions, same
 * PAUSE_* variables. The sequences differ from Go for the same seed; only the
 * distributions match.
 */
final class PauseSampler {
    enum Dist { NONE, FIXED, EXPONENTIAL, LOGNORMAL, PARETO }

    record Config(Dist dist, double probability, Duration fixed, Duration mean, Duration median,
                  double sigma, Duration scale, double alpha, Duration max, long seed) {
        Config {
            if (probability < 0 || probability > 1 || Double.isNaN(probability)) {
                throw new IllegalArgumentException("pause probability " + probability + " is outside [0, 1]");
            }
            switch (dist) {
                case EXPONENTIAL -> require(mean.isPositive(), "exponential pause needs a positive mean");
                case LOGNORMAL -> require(median.isPositive() && sigma > 0, "lognormal pause needs a positive median and sigma");
                case PARETO -> require(scale.isPositive() && alpha > 0, "pareto pause needs a positive scale and alpha");
                case FIXED -> require(!fixed.isNegative(), "fixed pause is negative");
                default -> { }
            }
        }

        static Config fromEnv(Env env) {
            Dist dist = Dist.valueOf(env.get("PAUSE_DIST", "none").trim().toUpperCase(Locale.ROOT));
            long seed = env.has("PAUSE_SEED") ? Long.parseUnsignedLong(env.get("PAUSE_SEED", "0")) : System.nanoTime();
            return new Config(dist,
                    Double.parseDouble(env.get("PAUSE_PROBABILITY", "1")),
                    env.duration("PAUSE_FIXED", Duration.ZERO),
                    env.duration("PAUSE_MEAN", Duration.ofSeconds(1)),
                    env.duration("PAUSE_MEDIAN", Duration.ofSeconds(1)),
                    Double.parseDouble(env.get("PAUSE_SIGMA", "1")),
                    env.duration("PAUSE_SCALE", Duration.ofSeconds(1)),
                    Double.parseDouble(env.get("PAUSE_ALPHA", "1.5")),
                    env.duration("PAUSE_MAX", Duration.ofMinutes(5)),
                    seed);
        }

        private static void require(boolean ok, String message) {
            if (!ok) {
                throw new IllegalArgumentException(message);
            }
        }
    }

    private final Config config;
    private final SplittableRandom random;

    PauseSampler(Config config) {
        this.config = config;
        this.random = new SplittableRandom(config.seed());
    }

    Config config() {
        return config;
    }

    /** Returns the next pause, zero when this operation does not pause. */
    synchronized Duration next() {
        if (config.dist() == Dist.NONE || random.nextDouble() >= config.probability()) {
            return Duration.ZERO;
        }
        double seconds = switch (config.dist()) {
            case FIXED -> config.fixed().toNanos() / 1e9;
            case EXPONENTIAL -> -Math.log(1 - random.nextDouble()) * seconds(config.mean());
            case LOGNORMAL -> seconds(config.median()) * Math.exp(config.sigma() * gaussian());
            case PARETO -> seconds(config.scale()) / Math.pow(1 - random.nextDouble(), 1 / config.alpha());
            default -> 0;
        };
        Duration d = seconds >= Long.MAX_VALUE / 1e9 ? Duration.ofSeconds(Long.MAX_VALUE / 1_000_000_000L)
                : Duration.ofNanos((long) (seconds * 1e9));
        Duration max = config.max();
        return !max.isZero() && d.compareTo(max) > 0 ? max : d;
    }

    private double gaussian() {
        // Box-Muller; 1-u keeps the logarithm finite.
        double u = 1 - random.nextDouble();
        double v = random.nextDouble();
        return Math.sqrt(-2 * Math.log(u)) * Math.cos(2 * Math.PI * v);
    }

    private static double seconds(Duration d) {
        return d.toNanos() / 1e9;
    }

    @Override
    public String toString() {
        return switch (config.dist()) {
            case FIXED -> "fixed(" + config.fixed() + ") p=" + config.probability();
            case EXPONENTIAL -> "exponential(mean=" + config.mean() + ") p=" + config.probability();
            case LOGNORMAL -> "lognormal(median=" + config.median() + ", sigma=" + config.sigma() + ") p=" + config.probability();
            case PARETO -> "pareto(scale=" + config.scale() + ", alpha=" + config.alpha() + ") p=" + config.probability();
            default -> "none";
        };
    }
}
