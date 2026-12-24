COMPOSE := docker compose -f deploy/docker-compose.yml

.PHONY: up down test test-php test-install integration load load-full

up:
	$(COMPOSE) up -d --build

down:
	$(COMPOSE) down

test:
	$(MAKE) -C engine vet test

# PHPUnit للـ SDK (أداة تطوير فقط عبر composer).
test-php:
	cd php-sdk && composer install -q && vendor/bin/phpunit

# deploy/install.sh على Ubuntu 22.04 بـ systemd داخل حاوية (--privileged)
test-install:
	bash tests/install/run.sh

# SPEC §11: الخبر العاجل + حمل ثابت + purge تحت الحمل + إعادة تشغيل المحرك تحت الحمل (مصغّر لجهاز واحد)
load:
	bash tests/load/herd.sh
	bash tests/load/scenarios.sh

# أرقام SPEC المطلقة: على سيرفر حقيقي وجهاز حمل منفصل (BARQ_BASE يشير للسيرفر)
load-full:
	BARQ_LOAD_RATE=5000 BARQ_LOAD_SECONDS=600 BARQ_LOAD_PAGES=5000 BARQ_LOAD_WORKERS=512 BARQ_LOAD_P99_MS=30 \
		bash tests/load/scenarios.sh

integration:
	bash tests/integration/edge.sh
	bash tests/integration/purge.sh
	bash tests/integration/persist.sh
	bash tests/integration/stale.sh
	bash tests/integration/esi.sh
	bash tests/integration/admin.sh

# أهداف داخلية (مستودع التطوير فقط)
-include internal.mk
