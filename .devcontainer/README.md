# تشغيل ARTEX على GitHub Codespaces (مجاني، من غير كارت)

الملفات في الفولدر ده إضافة بس. كود ARTEX الأصلي ما اتغيرش.

- `.devcontainer/devcontainer.json`: يجهز Codespace بـ Docker-in-Docker (Docker جوه الـ Codespace) ويفتح البورت 8787.
- `.devcontainer/codespaces-start.sh`: سكربت واحد يعمل `.env` بأسرار جديدة، ينزل صور ARTEX من GHCR، يشغل `postgres` + `artex` + `artex-runner` + `artex-worker` + `artex-egress-proxy`، ويطبع رابط الكونسول و setup token. بيستخدم صورة النسخة المترجمة `ghcr.io/alsadeghamd9-boop/artex:ar` لو متاحة، ويرجع لصورة `ghcr.io/baarai/artex:0.7.3` لو مش متاحة.
- `.github/workflows/artex-ar-image.yml`: يبني صورة `ghcr.io/alsadeghamd9-boop/artex:ar` من الفورك (فيها واجهة ARTEX بالعربي) وينشرها على GHCR تلقائياً.
- `.devcontainer/Dockerfile.worker-cyber`: صورة worker للفورك مبنية على `ghcr.io/baarai/artex-worker:0.7.3` ومضاف عليها أدوات الأمن السيبراني (فحص شبكات وويب وثغرات، كلمات مرور، Active Directory، تحليل حزم، استغلال، وأدوات حديثة زي nuclei وtrivy وtrufflehog).
- `.github/workflows/artex-worker-cyber.yml`: يبني صورة الـ worker دي وينشرها على `ghcr.io/alsadeghamd9-boop/artex-worker-cyber:latest` (ووسم `1.0.0`) بعد اختبار سريع إن الأدوات موجودة.

## الخطوات

### 1. مفتاح الموديل المجاني (قبل ما تعمل Codespace)

1. افتح <https://aistudio.google.com/apikey> وسجل دخول بحساب Google. مفيش كارت مطلوب.
2. اضغط **Create API key** وانسخ المفتاح.
3. افتح <https://github.com/settings/codespaces> → **New secret**:
   - الاسم: `ARTEX_LLM_API_KEY`
   - القيمة: المفتاح
   - Repository access: اختار `alsadeghamd9-boop/artex` (أو All repositories).
4. لو مش عايز تعمله دلوقتي: عادي، ARTEX هيشتغل، وهتقدر تحط المفتاح بعدين من صفحة **System → LLM** في الكونسول، أو تحطه في `.env` (سطر `OPENAI_API_KEY=`).

بديل مجاني تاني: **Groq** (<https://console.groq.com/keys>). حط المفتاح في secret اسمه `GROQ_API_KEY` من غير `ARTEX_LLM_API_KEY`، والسكربت هيستخدم `https://api.groq.com/openai/v1` وموديل `openai/gpt-oss-120b`.

### 2. اعمل Codespace

1. افتح <https://codespaces.new/alsadeghamd9-boop/artex>
2. سيب الماكينة على الافتراضي (2 core / 8 GB RAM) واضغط **Create Codespace**.
3. استنى لحد ما يخلص التجهيز (بيحمّل Docker-in-Docker، ممكن ياخد كذا دقيقة أول مرة).

### 3. شغل ARTEX بأمر واحد

في التيرمنال جوه الـ Codespace اكتب:

```bash
bash .devcontainer/codespaces-start.sh
```

أول مرة بينزل الصور (عدة جيجا) فاستنى. في الآخر هيطبع:

- **رابط الكونسول**: `https://<اسم-الكودسبيس>-8787.app.github.dev` (بورت 8787).
  - لو الرابط مش فاتح: من تاب **Ports** تحت، دوس على أيقونة الكرة الأرضية جنب بورت 8787.
  - لازم الـ CodeSpace يكون شغال. لو وقف، الرابط مش هيفتح.
- **Setup token**: كلمة الإعداد لمرة واحدة. تفتح الرابط، تلصقها في صفحة `/setup`، وتختار باسورد للأدمن.

لو التوكين مش ظهر في الآخر، شغّل:

```bash
bash .devcontainer/codespaces-start.sh --token
```

أو:

```bash
docker compose -f docker-compose.ghcr.yml logs artex | grep "Setup token"
```

### الواجهة بالعربي

- بعد ما تفتح الكونسول وتسجل الدخول، افتح قائمة المستخدم (تحت خالص في السايدبار) → **Preferences** → **Language** → **العربية**.
- لو لغة المتصفح عربي، ARTEX هيختار العربي لوحده أول مرة.
- الواجهة كلها عربية واتجاهها من اليمين للشمال (RTL)، والأكواد والأوامر والعناوين الإنجليزية بتفضل زي ما هي.
- لو الـ Codespace كان شغال من قبل: اعمل `git pull` في التيرمنال، وبعدها شغّل `bash .devcontainer/codespaces-start.sh` عشان ينزل الصورة الجديدة ويعيد تشغيل `artex`.
- لو الصورة `ghcr.io/alsadeghamd9-boop/artex:ar` مش متاحة (مثلاً لسه بتتبني أو الحزمة خاصة)، السكربت بيشتغل بالصورة الأصلية والواجهة تفضل إنجليزي. تقدر تشوف حالة البناء من <https://github.com/alsadeghamd9-boop/artex/actions>.

### صورة الـ worker بأدوات الأمن السيبراني

- السكربت بيدور على `ghcr.io/alsadeghamd9-boop/artex-worker-cyber:latest`. لو وصلها، بيكتب في `.env` السطر `ARTEX_WORKER_IMAGE=ghcr.io/alsadeghamd9-boop/artex-worker-cyber:latest` (ويحدّث `.env` القديم كمان)، وبعدها كل مهمة جديدة تشتغل في ساندبوكس فيه الأدوات دي.
- لو الصورة مش متاحة (مثلاً لسه بتتبني أو الحزمة خاصة)، السكربت بيرجع لصورة `ghcr.io/baarai/artex-worker:0.7.3` العادية ويكتب NOTE.
- بعد ما الشغل يبدأ: لو الصادر العربي أو القديم شغال، اعمل `git pull` ثم `bash .devcontainer/codespaces-start.sh` عشان `artex-runner` ياخد `ARTEX_WORKER_IMAGE` الجديد.
- القيود جوه الساندبوكس مقصودة: مفيش صلاحيات root/raw socket ومفيش كتابة غير في `/workspace` و`/tmp` و`/home/exec`، والخروج للنت بس عن طريق بروكسي المهمة. أدوات زي `masscan` و`aircrack-ng` و`tcpdump` و`bettercap` موجودة بس محتاجة صلاحيات مش متاحة جوه الساندبوكس.

### أوامر تانية

```bash
bash .devcontainer/codespaces-start.sh --status   # الحاويات والصحة والتوكين
bash .devcontainer/codespaces-start.sh --down     # وقف الحاويات (البيانات تفضل)
bash .devcontainer/codespaces-start.sh            # شغل تاني
```

## الحدود المجانية والبيانات

- **الحصة المجانية للحساب الشخصي (GitHub Free):** 120 core-hour في الشهر. الجهاز 2 core، يعني حوالي **60 ساعة تشغيل** في الشهر. والتخزين **15 GB-month** في الشهر. شوف استهلاكك من <https://github.com/codespaces>.
- **الوقف التلقائي:** الـ CodeSpace بيقف لوحده بعد **30 دقيقة** خمول (تقدر تزودها من الإعدادات لحد 240 دقيقة)، وبيتمسح تلقائياً بعد **30 يوم** من وقفه وهو شغال.
- **البيانات:**
  - قاعدة البيانات في Docker volume اسمه `artex-dind-docker` (بيفضل مع الـ CodeSpace).
  - الملفات والمفاتيح في `./data` و `./keys` جوه الريبو (مش مرفوعين على GitHub).
  - لو مسحت الـ CodeSpace، كل ده بيروح. اعمل نسخة احتياطية:

    ```bash
    bash scripts/backup.sh --with-data
    ```

    وبعدها نزّل ملف النسخة من فولدر `backups/` على جهازك.
- **الموارد:** 2 core و 8 GB RAM. مناسبة لمهام صغيرة ومتوسطة. المهام التقيلة ممكن توقف من الرام.
- **Ollama على Codespaces:** مش عملي. الجهاز 8 GB RAM ومن غير GPU، والموديلات المحلية كبيرة. استخدم مفتاح Gemini المجاني.
- **شروط الاستخدام:** Codespaces المجاني مخصص للتطوير والتجربة، مش لاستضافة سيرفر شغال 24 ساعة. ده للتجربة بس.
- **التطبيق الأصلي:** ARTEX مفتوح المصدر برخصة AGPL-3.0. لو عدلت فيه وشغلته للناس على الشبكة، لازم تنشر التعديلات.

## لو Docker في Codespaces ما نفع

- السكربت بيقولك بوضوح لو Docker مش شغال. جرّب **Codespaces: Rebuild Container** من Command Palette.
- لو Docker-in-Docker نفسه مشتغلش عندك: افتح Issue في ريبو ARTEX أو استخدم جهاز/سيرفر فيه Docker حقيقي. من غير Docker مش هينفع نشغل الـ runner والـ workers.
