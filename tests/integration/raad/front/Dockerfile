# المحرك الحقيقي وحده: حالة serve (ADR-010) تجعله يواجه الزائر بنفسه على 7080،
# فلا نموذج ولا عملية ثانية. نموذج barq-front انتهى دوره بإثبات الشكل التكاملي.
FROM barq-engine:latest
COPY barq.yaml /opt/barq/barq.yaml
COPY start.sh /usr/local/bin/start.sh
ENTRYPOINT []
CMD ["/bin/sh", "/usr/local/bin/start.sh"]
