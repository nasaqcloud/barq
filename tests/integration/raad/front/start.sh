#!/bin/sh
# المحرك الحقيقي بمستمع الزائر (engine.serve_listen). عنوان المصدر يأتي من البيئة
# لأن عنوان Apache في شبكة compose غير ثابت عبر البيئات.
set -e
mkdir -p /run/barq /etc/barq /var/cache/barq
cp /opt/barq/barq.yaml /etc/barq/barq.yaml
exec /usr/local/bin/barq-engine
