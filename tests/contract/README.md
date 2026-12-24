# اختبارات العقد (SPEC §11)

ملفات ثابتة يقرؤها أكثر من طرف، فيفشل أي تغيير في طرف دون الآخر:

- `esi/page.html`: صفحة بعلامات الأجزاء كما يبنيها الـ SDK (`php-sdk/tests/BarqTest.php` يتحقق أن `Barq::esi()`
  ينتج الملف حرفيًا)، و`esi/includes.json` ما يستخرجه المحرك منها (`engine/internal/esi/contract_test.go` يتحقق أن
  `esi.Scan` ينتجه). أي إضافة تنتج العلامات (Nasaq Cache لاحقًا) تثبت الملف نفسه.

بقية عقد `docs/api.md` مثبت حاليًا في اختبارات `engine/internal/api`.
