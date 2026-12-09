package com.github.ilyachern12.billing;

import java.time.Duration;
import java.util.LinkedHashMap;
import java.util.Map;
import org.slf4j.Logger;
import org.slf4j.LoggerFactory;
import org.springframework.boot.context.event.ApplicationReadyEvent;
import org.springframework.context.event.EventListener;
import org.springframework.http.ResponseEntity;
import org.springframework.web.bind.annotation.GetMapping;
import org.springframework.web.bind.annotation.PostMapping;
import org.springframework.web.bind.annotation.RequestParam;
import org.springframework.web.bind.annotation.RestController;

/**
 * POST /debit?account=&lt;id&gt;&amp;amount=&lt;n&gt;[&amp;pause=&lt;duration&gt;]. The pause
 * parameter overrides the sampled pause for one request, as in the Go
 * services, so scenario drivers can stall one instance only.
 */
@RestController
class DebitController {
    private static final Logger log = LoggerFactory.getLogger(DebitController.class);

    private final DebitService service;
    private final Settings settings;
    private final PauseSampler sampler;

    DebitController(DebitService service, Settings settings, PauseSampler sampler) {
        this.service = service;
        this.settings = settings;
        this.sampler = sampler;
    }

    @EventListener(ApplicationReadyEvent.class)
    void started() {
        log.atInfo().setMessage("starting")
                .addKeyValue("instance", settings.instance())
                .addKeyValue("lock_ttl", settings.lockTtl().toString())
                .addKeyValue("watchdog", settings.watchdog())
                .addKeyValue("pause", sampler.toString())
                .addKeyValue("pause_seed", Long.toUnsignedString(settings.pause().seed()))
                .log();
    }

    @GetMapping("/healthz")
    Map<String, String> health() {
        return Map.of("status", "ok");
    }

    @PostMapping("/debit")
    ResponseEntity<?> debit(@RequestParam long account, @RequestParam long amount,
                            @RequestParam(required = false) String pause) throws InterruptedException {
        if (amount <= 0) {
            return error(400, "bad_request", "amount must be positive", null);
        }
        Duration override = null;
        if (pause != null && !pause.isBlank()) {
            try {
                override = Durations.parse(pause);
            } catch (IllegalArgumentException e) {
                return error(400, "bad_request", e.getMessage(), null);
            }
        }
        try {
            return ResponseEntity.ok(service.debit(account, amount, override));
        } catch (DebitService.DebitException e) {
            log.atWarn().setMessage("debit failed").addKeyValue("account", account)
                    .addKeyValue("code", e.code).addKeyValue("error", e.getMessage()).log();
            return error(e.status, e.code, e.getMessage(), e.partial);
        }
    }

    private static ResponseEntity<Map<String, Object>> error(int status, String code, String message, Object result) {
        Map<String, Object> body = new LinkedHashMap<>();
        body.put("error", message);
        body.put("code", code);
        if (result != null) {
            body.put("result", result);
        }
        return ResponseEntity.status(status).body(body);
    }
}
