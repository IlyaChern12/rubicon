package com.github.ilyachern12.billing;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertThrows;
import static org.junit.jupiter.api.Assertions.assertTrue;

import java.time.Duration;
import java.util.Arrays;
import java.util.Map;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;

class PauseSamplerTest {

    private static PauseSampler.Config config(PauseSampler.Dist dist, double p) {
        return new PauseSampler.Config(dist, p, Duration.ofSeconds(60), Duration.ofSeconds(2),
                Duration.ofSeconds(3), 0.5, Duration.ofSeconds(1), 2, Duration.ZERO, 1);
    }

    @Test
    void fixedAndNone() {
        assertEquals(Duration.ofSeconds(60), new PauseSampler(config(PauseSampler.Dist.FIXED, 1)).next());
        assertEquals(Duration.ZERO, new PauseSampler(config(PauseSampler.Dist.NONE, 1)).next());
        assertEquals(Duration.ZERO, new PauseSampler(config(PauseSampler.Dist.FIXED, 0)).next());
    }

    /** Medians against closed forms: ln2*mean, median, scale*2^(1/alpha). */
    @ParameterizedTest
    @CsvSource({"EXPONENTIAL,1.3863", "LOGNORMAL,3.0", "PARETO,1.4142"})
    void medians(PauseSampler.Dist dist, double want) {
        PauseSampler s = new PauseSampler(config(dist, 1));
        double[] xs = new double[20001];
        for (int i = 0; i < xs.length; i++) {
            xs[i] = s.next().toNanos() / 1e9;
        }
        Arrays.sort(xs);
        double got = xs[xs.length / 2];
        assertTrue(Math.abs(got - want) / want < 0.05, dist + " median " + got + ", want " + want);
    }

    @Test
    void maxCapsHeavyTail() {
        var cfg = new PauseSampler.Config(PauseSampler.Dist.PARETO, 1, Duration.ZERO, Duration.ZERO, Duration.ZERO,
                0, Duration.ofSeconds(1), 0.05, Duration.ofSeconds(10), 3);
        PauseSampler s = new PauseSampler(cfg);
        for (int i = 0; i < 1000; i++) {
            assertTrue(s.next().compareTo(Duration.ofSeconds(10)) <= 0);
        }
    }

    @Test
    void validation() {
        assertThrows(IllegalArgumentException.class, () -> config(PauseSampler.Dist.FIXED, 1.5));
        assertThrows(IllegalArgumentException.class, () -> new PauseSampler.Config(PauseSampler.Dist.EXPONENTIAL, 1,
                Duration.ZERO, Duration.ZERO, Duration.ZERO, 1, Duration.ZERO, 1, Duration.ZERO, 0));
    }

    @Test
    void fromEnv() {
        var cfg = PauseSampler.Config.fromEnv(new Env(Map.of(
                "PAUSE_DIST", "lognormal", "PAUSE_MEDIAN", "2s", "PAUSE_SIGMA", "0.7",
                "PAUSE_PROBABILITY", "0.1", "PAUSE_SEED", "11")));
        assertEquals(PauseSampler.Dist.LOGNORMAL, cfg.dist());
        assertEquals(Duration.ofSeconds(2), cfg.median());
        assertEquals(11, cfg.seed());
        assertEquals("lognormal(median=PT2S, sigma=0.7) p=0.1", new PauseSampler(cfg).toString());
    }
}
