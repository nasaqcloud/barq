# إعداد تمرير PHP المشترك بين المسار العادي ومسار stale-if-error.
fastcgi_pass  php_fpm;
include       fastcgi_params;
fastcgi_param SCRIPT_FILENAME $document_root$fastcgi_script_name;
fastcgi_param HTTPS $https if_not_empty;
# المصدر يرد دائمًا بلا ضغط: المحرك يخزن الخام ويضغط مسبقًا (ADR-003)
fastcgi_param HTTP_ACCEPT_ENCODING "";
# إشارة للمصدر أن Barq أمامه (ADR-007): القيمة إصدار عقد docs/api.md. fastcgi_param لا هيدر HTTP،
# فلا يزوّرها زائر؛ الإضافة تكتشف بها Barq بلا إعداد يدوي.
fastcgi_param BARQ_EDGE 1;
