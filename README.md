# pgtool

İki PostgreSQL veritabanı arasındaki **şema ve veri farklarını** bulan ve onları **tek yönlü veya çift yönlü** eşitleyen, ayrıca **zamanlanmış yedek alıp geri yükleyen** hafif ve hızlı bir araç. CLI ve gömülü web arayüzü aynı tek binary içinde gelir (~12 MB). Diff ve sync için başka bir şey gerekmez; yedekleme PostgreSQL'in kendi istemci araçlarını (`pg_dump`, `pg_restore`, `psql`) kullanır.

## Neden Go?

- **Tek statik binary**: kurulum yok, `scp` edip çalıştırırsın; Mac, Linux, Windows için çapraz derleme tek komut.
- **Hızlı ve az bellek**: 2 milyon satırlık tablo diff'i ~4 saniye, en yüksek bellek ~12 MB (testte ölçüldü).
- **pgx**: Go'nun en hızlı ve en olgun PostgreSQL sürücüsü.
- **Web arayüzü binary'ye gömülü** (`embed`), ayrı bir frontend sunucusu gerekmiyor.

## Kurulum

```bash
make build            # bin/pgtool
make release          # dist/ altında mac/linux/windows binary'leri
```

## Kullanım

```bash
export PGTOOL_FROM=postgres://user:pass@host-a:5432/app
export PGTOOL_TO=postgres://user:pass@host-b:5432/app

pgtool diff                         # şema + veri farkları (fark varsa çıkış kodu 1)
pgtool diff --sql --schema-only     # hedefe uygulanacak SQL script'i
pgtool diff --json                  # makine okunur rapor

pgtool sync                         # A → B, planı gösterir, onay ister
pgtool sync --dry-run               # hiçbir şey değiştirmez
pgtool sync --drop --delete --yes   # B'yi A'nın birebir aynısı yap (A'da olmayanları da siler)

pgtool sync --mode two-way                          # A ⇄ B
pgtool sync --mode two-way --conflict newer:updated_at

pgtool serve                        # web arayüzü: http://127.0.0.1:8080
```

### Bayraklar

| Bayrak | Açıklama |
|---|---|
| `--from`, `--to` | Bağlantı cümlesi veya `@profil` (ya da `PGTOOL_FROM`, `PGTOOL_TO`) |
| `--mode one-way\|two-way` | Tek yönlü (A → B) veya çift yönlü |
| `--conflict from\|to\|skip\|newer:<kolon>` | Çift yönde iki tarafta da değişmiş satır/şema için kim kazanır |
| `--schema-only`, `--data-only` | Sadece şema veya sadece veri |
| `--include`, `--exclude` | Tablo filtresi, glob: `public.*`, `orders`, `audit_*` |
| `--drop` | Tek yönde: A'da olmayan şema nesnelerini B'den sil |
| `--delete` | Tek yönde: A'da olmayan satırları B'den sil |
| `--fire-triggers` | Satır yazarken kullanıcı trigger'ları çalışsın (varsayılan: kapalı) |
| `--mask`, `--mask-file` | Tek yönde: kişisel verileri kopyalarken değiştir ([Veri maskeleme](#veri-maskeleme)) |
| `--batch` | Batch başına satır (varsayılan 2000) |

## Nasıl çalışır

**Şema**: Her iki veritabanının katalogu okunur (şemalar, extension'lar, enum'lar, sequence'lar, tablolar, kolonlar, PK/UNIQUE/CHECK/FK/EXCLUDE constraint'leri, index'ler, view ve materialized view'lar, fonksiyon/prosedürler, trigger'lar). Farklar `ekle / değiştir / sil` olarak sınıflanır ve bağımlılık sırasına göre DDL üretilir. DDL'ler tek transaction içinde uygulanır.

**Veri**: Primary key'i olan her tablo için iki taraftan `PK + md5(satır)` akışı aynı sırayla çekilir ve Go'da merge-join yapılır. Tablo ne kadar büyük olursa olsun bellek sabit kalır; sadece farklı olan anahtarlar batch'ler halinde tutulur. Farklı satırlar `unnest` ile toplu `INSERT ... ON CONFLICT DO UPDATE` ve `DELETE` olarak yazılır. Okuma modunda 4 tablo paralel karşılaştırılır.

**Yazma**: Veri her veritabanında tek transaction içinde yazılır. Varsayılan olarak `session_replication_role = replica` kullanılır (trigger'lar ve FK kontrolleri çalışmaz, kopyalanan satırlar birebir aynı kalır). Kullanıcının bu yetkisi yoksa tablolar FK sırasına göre yazılır. Yazma sonunda serial/identity sequence'ları tablodaki en büyük değerin ilerisine alınır, böylece yeni insert'ler çakışmaz.

### Çift yönlü sync kuralları

- Sadece bir tarafta olan nesne/satır diğer tarafa kopyalanır.
- İki tarafta da olup farklı olanlar `--conflict` ile çözülür: `from` (A kazanır), `to` (B kazanır), `skip` (dokunma, raporla), `newer:<kolon>` (o kolondaki zaman/sayı değeri büyük olan kazanır; şema farkları için `skip` gibi davranır).
- **Silme yapılmaz**: durum tutmadan "B'de silinmiş satır" ile "A'ya yeni eklenmiş satır" ayırt edilemez. Bu yüzden `--drop` ve `--delete` sadece tek yönde çalışır.

## Veri maskeleme

Production'dan geliştirme ortamına kopyalarken e-posta, telefon, ad gibi alanları sahteleriyle değiştirir. Maskeleme kaynak veritabanının içinde yapılır, yani maskelenen kolonların gerçek değerleri oradan hiç çıkmaz.

```bash
pgtool mask --from @prod > mask.txt                       # kolon adlarına bakıp kural önerir
pgtool sync --from @prod --to @dev --mask-file mask.txt
pgtool sync --from @prod --to @dev --mask auto            # önerilenlerin hepsini uygula
```

```
# mask.txt: [şema.]tablo.kolon=yöntem, * kullanılabilir, sonraki kural öncekini ezer
*.email=email
users.phone=phone
users.notes=null
settings.data=fixed:{}
```

| Yöntem | Sonuç |
|---|---|
| `email` | `user_1f3a…@example.com` |
| `phone` | `+999` ve 11 rakam (gerçek bir ülke kodu değil) |
| `name`, `first_name`, `last_name` | listeden bir ad |
| `hash` | 32 haneli hex; metin ve uuid için |
| `last4` | `****1234` |
| `year` | aynı yılın 1 Ocak'ı; tarihler için |
| `null`, `fixed:METİN` | boş veya sabit değer |
| `keep` | maskeleme, önceki kurala istisna |

- **Öneriler kolon adına göre tahmindir.** Serbest metin ve JSON içindeki kişisel veriler bulunmaz; listeyi kendin de kontrol et. Kişisel veri gibi görünen ama maskelenmeyen kolonlar her raporda uyarı olarak çıkar.
- Aynı değer her zaman aynı sonucu verir: ikinci sync'te fark çıkmaz, farklı tablolardaki aynı e-posta yine eşleşir. Bunu sağlayan gizli anahtar ilk kullanımda üretilip bağlantı parolalarıyla aynı yerde saklanır. Birden çok bilgisayarda aynı sonucu almak için hepsinde aynı `PGTOOL_MASK_KEY`'i ayarla.
- Hedefte daha önce maskelenmeden kopyalanmış satırlar bir sonraki maskeli sync'te değiştirilir. Kaynakta artık olmayan satırlar için `--delete` de gerekir.
- Hiçbir kolonla eşleşmeyen kural hatadır ve hiçbir şey yazılmadan durur. Primary key maskelenemez; foreign key'in iki tarafı aynı yöntemle maskelenmelidir.
- `name` farklı kişilere aynı adı verebilir. UNIQUE kolonlarda `email` veya `hash` kullan.
- Yalnızca tek yönlü diff ve sync için geçerlidir. Yedekler maskelenmez.

## Bağlantı profilleri

```bash
pgtool conn add prod postgres://user@host:5432/app    # parolayı sorar, ekranda göstermez
pgtool conn add dev  postgres://user:pass@localhost/app
pgtool conn list
pgtool conn test prod

pgtool diff --from @prod --to @dev                    # bağlantı cümlesi istenen her yerde @isim
pgtool backup add prod --url @prod/baska_db --storage r2   # aynı sunucuda başka veritabanı
```

Web arayüzünde **Connections** sayfasından yönetilir; diff, yedekleme ve geri yükleme formlarında listeden seçilir.

Parolalar sistemin anahtar zincirinde durur: macOS Keychain, Windows Credential Manager veya Linux Secret Service. Yedekleme parolaları, şifreleme parolaları ve S3 anahtarları da oraya yazılır. Önceki sürümden kalan düz metin parolalar, ayarlarda ilk değişiklik kaydedildiğinde kendiliğinden taşınır.

- Anahtar zinciri olmayan Linux sunucularında parolalar config dosyasında düz metin kalır ve pgtool bunu söyler. `PGTOOL_KEYCHAIN=off` aynı davranışı her sistemde seçer.
- `config.json` başka bir bilgisayara kopyalanırsa parolalar gelmez, yeniden girmek gerekir.

### Bağlanamıyorsan

```bash
pgtool conn test prod                       # veya bir bağlantı cümlesi
```

Ayarları, adresi, portu, SSL'i, girişi ve yetkileri sırayla dener; takıldığı adımı ve büyük olasılıkla ne yapman gerektiğini söyler. Aynı test **Connections** sayfasındaki "Test connection" düğmesindedir. Yalnızca sistem kataloglarını okur.

pgtool doğrudan bağlantı ister; PgBouncer gibi bir havuzun adresi çalışmaz.

### SSH tüneli

Dışarıya kapalı bir veritabanına, ona erişebilen bir sunucu üzerinden bağlanır. Diff, sorgu, izleme, migration, yedek ve geri yükleme aynı profili kullanır.

```bash
pgtool conn add prod postgres://user@10.0.0.5:5432/app --ssh ubuntu@bastion.example.com --ssh-key ~/.ssh/id_ed25519
pgtool conn test prod                       # sunucunun parmak izini gösterir ve onayını ister
```

- Host ve port, veritabanının **SSH sunucusundan görünen** adresidir. İkisi aynı makinedeyse `localhost` yaz.
- `--ssh-key` verilmezse SSH agent ve `~/.ssh` altındaki anahtarlar denenir. Web arayüzünde anahtar yapıştırılabilir veya parola kullanılabilir; bunlar bağlantı parolasıyla aynı yerde saklanır.
- Tanınmayan sunucuya bağlanılmaz. Parmak izi `known_hosts` içinde olmalı veya bir kez onaylanmalıdır; sonradan değişirse bağlantı reddedilir.
- `pg_dump` ve `pg_restore` çalışırken `127.0.0.1` üzerinde geçici bir port açılır.
- Tünelden yazmak, her batch sunucuyu beklediği için doğrudan bağlantıdan belirgin şekilde yavaş olabilir. Okuma ve karşılaştırma çok az etkilenir.

### Zaman aşımı ve kopmalar

| Ayar | Varsayılan | |
|---|---|---|
| `connect_timeout` | 10 saniye | Sunucunun yanıt vermesi için beklenen süre |
| `query_timeout` | sınırsız | Sorgu editörü ve `pgtool query` için; karşılaştırma, yedek ve migration'ları etkilemez |

İkisi de saniyedir. `conn add` komutunda `--connect-timeout` ve `--query-timeout`, bağlantı cümlesinde `?connect_timeout=5&query_timeout=30` olarak verilir.

- Sunucu geçici olarak kabul etmiyorsa (başlıyor, bağlantı sınırı dolu, bağlantı kesildi) en çok 3 kez denenir. Yanlış parola ve zaman aşımı tekrar denenmez.
- Karşılaştırma sırasında bağlantı koparsa yalnızca o tablo baştan okunur.
- **Yazma hiçbir zaman kendiliğinden tekrarlanmaz.** Kopan bir sync'te o çalıştırmanın veri değişiklikleri geri alınır. Kopma tam commit sırasında olursa sonuç bilinemez, pgtool bunu söyler.
- Ölü bağlantı yaklaşık 90 saniyede fark edilir. Aynı yoklamalar, uzun sorgularda güvenlik duvarının sessiz bağlantıyı kapatmasını da önler.

## Sorgu editörü

Web arayüzündeki **Query** sayfasında SQL yazıp çalıştırırsın (⌘↵ veya Ctrl+↵; seçili metin varsa yalnızca o çalışır). Solda tablolar ve kolonlar, altta sonuçlar durur. Sonuçlar CSV veya JSON olarak indirilir.

```bash
pgtool query --conn @prod "select * from orders limit 10"
pgtool query --conn @prod --format csv "select * from orders" > orders.csv
echo "update orders set note = null" | pgtool query --conn @dev --write -
```

- **Varsayılan salt okunurdur.** Veri değiştirmek için arayüzde "Allow writes", CLI'da `--write` gerekir. Bu, kazara yazmayı önler; güvenlik sınırı değildir, çünkü SQL içinden kapatılabilir. Kesin koruma için salt okunur bir veritabanı kullanıcısı kullan.
- Arayüz ilk 1000 satırı gösterir. Dışa aktarma hepsini alır; bunun için sorguyu salt okunur olarak yeniden çalıştırır.
- Bir seferde gönderilen birden çok komut tek transaction'dır: biri hata verirse hepsi geri alınır. `COMMIT` edilmemiş `BEGIN` geri alınır ve uyarı çıkar.
- **Cancel** sorguyu sunucuda da durdurur.
- Arayüzde çalışan son 500 sorgu, config dosyasının yanındaki `history.jsonl` içinde tutulur. İçinde `password` geçenler kaydedilmez.
- `COPY ... FROM STDIN` desteklenmez.

## Canlı izleme

Web arayüzündeki **Monitor** sayfası 2 saniyede bir yenilenir: bağlantı sayısı, aktif sorgular, saniyedeki transaction, cache isabet oranı ve oturumlar. Bir oturum başkasını bekliyorsa kimi ve hangi kilidi beklediği görünür. Oturumun sorgusunu iptal edebilir veya oturumu kapatabilirsin.

```bash
pgtool monitor --conn @prod --watch 2s        # oturumlar ve kilitler
pgtool monitor --conn @prod slow --sort mean  # yavaş sorgular
pgtool monitor --conn @prod tables            # boyutlar ve şişme
pgtool monitor --conn @prod indexes --json
pgtool monitor --conn @prod cancel 1234       # sorguyu iptal et (kill: oturumu kapat)
```

- **Yavaş sorgular** `pg_stat_statements` eklentisini ister. Kurulu değilse pgtool ne yapılacağını söyler.
- **Şişme (bloat)** planlayıcı istatistiklerinden tahmin edilir, tabloyu taramaz. İstatistik yoksa boş görünür; `ANALYZE` çalıştırmak yeterlidir. Index tahmini yalnızca B-tree içindir.
- Başka kullanıcıların sorgularını görmek için kullanıcıya `pg_monitor` rolü verilmelidir.
- İzlemenin kendisi de sunucuda saniyede yaklaşık bir transaction üretir ve bir iki bağlantı kullanır. Sekme arka plandayken durur.

## Sağlık uyarıları

Veritabanındaki index ve vacuum sorunlarını bulur, her biri için çözecek SQL'i gösterir. Yalnızca sistem kataloglarını okur; tabloları taramaz ve hiçbir şeyi değiştirmez.

```bash
pgtool health --conn @prod          # bir kez bak (sorun varsa çıkış kodu 1)

pgtool notify add ekip --slack 'https://hooks.slack.com/services/...'
pgtool notify add posta --smtp smtp.example.com:587 --user U --password P --from pgtool@example.com --to ben@example.com
pgtool notify test ekip
pgtool health add production --conn @prod --schedule "0 9 * * *" --notify ekip,posta
```

| Uyarı | Ne zaman |
|---|---|
| Kullanılmayan index | Hiç taranmamış, 1 MB'tan büyük. En az 7 günlük istatistik ister |
| Tekrarlayan index | Kolonları başka bir index'in aynısı veya başlangıcı |
| Index'siz foreign key | 1 MB'tan büyük tabloda; karşı tablodan her silme tüm tabloyu okur |
| Geçersiz index | Yarıda kalmış `CREATE INDEX CONCURRENTLY` |
| Vacuum ihtiyacı | Satırların %30'undan fazlası ve en az 10.000 satır ölü |
| Transaction ID tükenmesi | Zorunlu durmaya giden yolun yaklaşık yarısı; %70'ten sonra kritik |

- Mesaj yalnızca bir sorun **yeni çıktığında veya çözüldüğünde** gönderilir. Veritabanına üç denemede de ulaşılamazsa o da bildirilir.
- Zamanlanmış kontroller `pgtool serve` içinde çalışır. Onu kullanmıyorsan `pgtool health run production` komutunu cron'dan çağır.
- Kullanım sayıları her sunucuda ayrı tutulur. Bir index'i silmeden önce read replica'larda da kullanılmadığına bak.
- UNIQUE, primary key ve bir foreign key'e yarayan index'ler hiç kullanılmamış olsa da "kullanılmayan" sayılmaz.
- Webhook adresi ve SMTP parolası bağlantı parolalarıyla aynı yerde saklanır. Mesajlarda tablo ve index adları bulunur, satır verisi bulunmaz.

## Migration'lar

Şema farkını sürümlü SQL dosyalarına çevirir ve bu dosyaları sırayla uygular. Dosyalar projenin git deposunda durur; hangi veritabanına hangilerinin uygulandığı o veritabanındaki `pgtool.migrations` tablosunda tutulur. Aynı işler web arayüzündeki **Migrations** sayfasından da yapılır.

```bash
pgtool migrate new "add orders" --from @dev --to @prod  # farktan dosya üret (ileri ve geri alma SQL'i)
pgtool migrate new "backfill notes"                     # boş dosya, SQL'i sen yaz
pgtool migrate status --to @prod
pgtool migrate up     --to @prod                        # bekleyenleri uygula (--dry-run: sadece göster)
pgtool migrate down   --to @prod                        # sonuncuyu geri al
pgtool migrate mark 20261222090229 --to @dev            # çalıştırmadan uygulanmış say
```

Klasör `./migrations`'tır; `--dir` veya `PGTOOL_MIGRATIONS` ile değişir. Dosyalar dbmate ile aynı biçimdedir:

```sql
-- migrate:up
ALTER TABLE orders ADD COLUMN note text;

-- migrate:down
ALTER TABLE orders DROP COLUMN note;
```

- **Üretilen dosyayı uygulamadan önce oku.** Kolon adı değişikliği fark olarak "ekle" ve "sil" görünür, veriyi taşımaz. Yalnızca hedefte olan nesneler `--drop` verilmedikçe dosyaya girmez.
- Dosyayı `@dev`'den ürettiysen değişiklik orada zaten vardır; `@dev` için `mark` kullan.
- Her migration kendi transaction'ında çalışır. Hata verirse o migration geri alınır, sonrakiler çalışmaz ve hata dosya adı ile satırı gösterir.
- `CREATE INDEX CONCURRENTLY` gibi transaction içinde çalışmayan komutlar için `-- migrate:up transaction:false` yaz. Böyle bir dosya yarıda kalırsa çalışan kısmı geri alınmaz.
- Geri alma, eklenen tablo ve kolonları içindeki veriyle birlikte siler. PostgreSQL enum'dan değer silemediği için yeni enum değerleri geri alınmaz.
- Uygulandıktan sonra değiştirilen dosya `changed`, silinen dosya `missing` görünür.
- `--lock-timeout 5s`, kilitli bir tabloyu beklerken diğer sorguları da bekletmemek için kullanılır.

## Yedekleme ve geri yükleme

```bash
# 1. Yedeklerin duracağı yer: yerel klasör, S3, R2 veya uyumlu bir servis
pgtool storage add disk --path ~/Backups/postgres
pgtool storage add r2 --endpoint https://HESAP.r2.cloudflarestorage.com --bucket yedekler \
  --access-key '${R2_KEY}' --secret-key '${R2_SECRET}'

# 2. Yedekleme işi: her gece 03:00, şifreli, en az son 7 yedek ve son 30 gün
pgtool backup add prod --url '${PROD_URL}' --storage r2 --schedule "0 3 * * *" \
  --passphrase '${BACKUP_PASS}' --keep-last 7 --keep-days 30

pgtool backup run prod          # hemen yedek al (--all: hepsi)
pgtool backup list
pgtool backup verify prod       # son yedeği indir, çöz ve baştan sona oku; veritabanına dokunmaz

# 3. Geri yükleme
pgtool restore prod --new-db prod_kontrol      # yeni veritabanına, mevcut olana dokunmaz
pgtool restore prod --overwrite                # mevcut veritabanının üzerine, onay ister
pgtool restore prod DOSYA --new-db x --to postgres://...   # başka sunucuya, belirli bir yedek
```

Aynı işlemler web arayüzündeki **Backups** sayfasında da var.

- **Zamanlama** `pgtool serve` açıkken çalışır, saatler yereldir. Bilgisayar kapalıyken veya uykudayken kaçan yedek, açılınca bir kez alınır. Başarısız yedek 5 dakika arayla en çok 3 kez denenir. `serve` kullanmıyorsan sistemin cron'una `pgtool backup run --all` ekleyebilirsin.
- **İstemci araçları**: `pg_dump` sürümü sunucudan eski olamaz. Bilinen kurulum yerleri taranır ve uygun sürüm seçilir; farklı bir yerdeyse `PGTOOL_PG_BIN` ile göster. macOS: `brew install libpq`.
- **Dosyalar** standart `pg_dump` custom formatındadır. Şifreli olanlar [age](https://age-encryption.org) ile sarılır; yani pgtool olmadan da `age -d` ve `pg_restore` ile açılır.
- **Şifre kaybolursa şifreli yedekler açılamaz.** Şifreyi ayrıca güvenli bir yerde sakla.
- **Saklama**: iki kural birden verilirse yedek ancak ikisini de aştığında silinir. En yeni yedek hiçbir zaman silinmez, pgtool'un oluşturmadığı dosyalara dokunulmaz.
- **Geri yüklemeden önce** dosyanın tamamı geçici klasöre indirilip çözülür, bu yüzden orada açılmış yedek kadar boş yer gerekir. Üzerine yazma tek transaction'dır, hata olursa geri alınır (`--jobs` 1'den büyükse alınmaz). Yedekten sonra eklenmiş tablolar yerinde kalır.
- Roller, tablespace'ler ve sunucu ayarları yedeğe dahil değildir. Hedef sunucuda aynı roller yoksa `--no-owner` kullan.

Ayarlar kullanıcının config klasöründe `pgtool/config.json` dosyasındadır (`PGTOOL_CONFIG` ile değişir) ve yalnızca sahibi okuyabilir. Parola yerine `${DEGISKEN}` yazarsan değer çalışma anında ortam değişkeninden alınır.

## Bilinen sınırlar

- Primary key'i olmayan tablolar veri sync'inde atlanır (raporda görünür).
- Partition'lı tablolarda sadece ana tablo yönetilir, partition'lar oluşturulmaz.
- Identity/generated kolon tanımı değişikliği otomatik uygulanmaz, raporda "manual change needed" olarak çıkar.
- Rol, yetki (GRANT), RLS policy, yorum, domain ve composite type henüz karşılaştırılmıyor.
- Çift yönde iki veritabanının commit'i ayrıdır: hedef commit olduktan sonra kaynak commit'i başarısız olursa yarım kalabilir.

## Web arayüzü

`pgtool serve` varsayılan olarak sadece `127.0.0.1`'de dinler. Diff sayfası bağlantı cümlelerini sadece tarayıcı oturumunda tutar; kayıtlı yedekleme parolaları tarayıcıya hiç gönderilmez.

Tek başına kullanırken kendi bilgisayarında giriş sorulmaz. Başkalarının erişebileceği bir adreste (`--addr 0.0.0.0:8080`) kullanıcı hesapları kendiliğinden açılır. Loopback'te de istersen `--login` ver. Hesap yerine tek ortak parola yeterliyse `PGTOOL_PASSWORD` ayarla; tarayıcı bu parolayı sorar (kullanıcı adı önemsizdir).

## Kendi sunucunda çalıştırma

Tek konteyner, ek veritabanı gerekmez. İmajda pgtool ile PostgreSQL 18'in `pg_dump`, `pg_restore` ve `psql` araçları bulunur; root olmayan bir kullanıcıyla çalışır. Her şey `/data` diskinde durur.

### Kubernetes

```bash
helm install pgtool oci://ghcr.io/yomralioglumert/charts/pgtool -n pgtool --create-namespace
# veya bu depodan: helm install pgtool deploy/helm/pgtool -n pgtool --create-namespace

kubectl -n pgtool logs deploy/pgtool | grep "setup code"     # ilk yöneticiyi açmak için
kubectl -n pgtool port-forward svc/pgtool 8080:80            # http://localhost:8080
```

Dışarı açmak için `values.yaml`:

```yaml
ingress:
  enabled: true
  className: nginx
  host: pgtool.example.com
  tlsSecret: pgtool-tls
  annotations:
    nginx.ingress.kubernetes.io/proxy-read-timeout: "3600"   # büyük sync tek uzun istektir
timezone: Europe/Istanbul
```

Gateway API için `httpRoute`, diğer ayarlar için [values.yaml](deploy/helm/pgtool/values.yaml) dosyasına bak.

### Docker

```bash
export PGTOOL_SECRET_KEY=$(openssl rand -hex 32)      # bir kopyasını sakla
docker compose up -d
docker compose logs pgtool | grep "setup code"
```

### Bilmen gerekenler

- **`PGTOOL_SECRET_KEY` kayıtlı parolaları şifreler (AES-256-GCM).** Kaybolursa bağlantı, depo ve yedek parolaları okunamaz. Helm bunu ilk kurulumda üretir ve `<ad>-key` Secret'ında tutar. Kopyasını kümenin dışında sakla. Argo CD gibi chart'ı yalnızca render eden araçlarda `secretKey.existingSecret` kullan, yoksa anahtar her seferinde değişir.
- **HTTPS'i öndeki proxy sağlar**, pgtool düz HTTP konuşur.
- **Tek kopya çalışır.** Zamanlayıcı ve dosyalar tek diskte olduğu için replica sayısı artırılamaz.
- `helm uninstall` diski ve anahtarı silmez.
- Yedekleri aynı diske değil, mümkünse S3 uyumlu bir depoya al.

### Kullanıcılar ve roller

| Rol | Yapabildikleri |
|---|---|
| `viewer` | Diff, yedek, migration, izleme ve sağlık ekranlarını görür. Bir şey değiştiremez, SQL çalıştıramaz |
| `editor` | Kayıtlı bağlantılarda SQL, sync, migration, yedek ve geri yükleme |
| `admin` | Ayrıca bağlantılar, depolar, bildirim kanalları, kullanıcılar ve etkinlik kaydı |

- Roller tüm kayıtlı bağlantılar için geçerlidir; bağlantı başına yetki henüz yok. İzleme ekranı, içinde veri olabilecek sorgu metinlerini `viewer`'a da gösterir.
- Editörün gücü, kayıtlı bağlantının veritabanındaki yetkisi kadardır. Bağlantıyı yalnızca gereken yetkilere sahip bir rolle kaydet.
- Bağlantı cümlesini yalnızca yöneticiler elle yazabilir; diğerleri kayıtlı bağlantıları `@ad` veya `@ad/veritabanı` olarak kullanır.
- Migration klasörü sunucuda `PGTOOL_MIGRATIONS` (varsayılan `/data/migrations`) içinde kalır.
- **Users** sayfasındaki etkinlik kaydı kimin neyi ne zaman yaptığını gösterir. Aynı satırlar konteyner loguna da yazılır.
- Oturum 7 gün sürer. Aynı adresten bir dakikada 5 hatalı denemeden sonra giriş bekletilir.
- Yöneticinin parolası unutulursa: `kubectl -n pgtool exec -it deploy/pgtool -- pgtool user password AD`

| Değişken | |
|---|---|
| `PGTOOL_SECRET_KEY` | Kayıtlı parolaları şifreleyen anahtar, en az 16 karakter |
| `PGTOOL_ADMIN_USER`, `PGTOOL_ADMIN_PASSWORD` | İlk yöneticiyi kurulum kodu olmadan oluşturur; hesap varsa etkisizdir |
| `PGTOOL_TRUST_PROXY=true` | İstemci adresini `X-Forwarded-For`'dan al; yalnızca önünde bir proxy varsa aç |
| `PGTOOL_MIGRATIONS` | Migration dosyalarının klasörü |
| `TZ` | Yedekleme saatlerinin saat dilimi |

### Yayınlama

`v0.2.0` gibi bir etiket push edildiğinde GitHub Actions imajı (amd64, arm64) ve chart'ı `ghcr.io`'ya gönderir.

## Test

```bash
# İki boş, atılabilir veritabanı gerekir
make test PGTOOL_TEST_A=postgres://.../a PGTOOL_TEST_B=postgres://.../b
```

## Yapı

```
cmd/pgtool/          CLI giriş noktası
internal/pg/         bağlantı ve ortak yardımcılar
internal/catalog/    şema okuma
internal/schemadiff/ şema karşılaştırma ve DDL üretimi
internal/datasync/   streaming veri diff ve sync
internal/mask/       kişisel veri kuralları ve maskeleme ifadeleri
internal/engine/     şema + veri akışını birleştirir (CLI ve web ortak kullanır)
internal/config/     bağlantı profilleri, depolar, yedekleme işleri ve anahtar zinciri
internal/backup/     pg_dump/pg_restore, şifreleme, depolama, zamanlayıcı
internal/query/      SQL çalıştırma, dışa aktarma ve geçmiş
internal/health/     sağlık kontrolleri, bildirim kanalları ve zamanlama
internal/migrate/    migration dosyaları, uygulama ve geri alma
internal/monitor/    oturumlar, kilitler, yavaş sorgular, boyut ve şişme
internal/auth/       web kullanıcıları, oturumlar ve etkinlik kaydı
internal/web/        HTTP API ve gömülü arayüz
deploy/helm/pgtool/  Kubernetes kurulumu
```

## Lisans

[Apache License 2.0](LICENSE)
