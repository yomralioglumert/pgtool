# pgtool

İki PostgreSQL veritabanı arasındaki **şema ve veri farklarını** bulan ve onları **tek yönlü veya çift yönlü** eşitleyen hafif ve hızlı bir araç. CLI ve gömülü web arayüzü aynı tek binary içinde gelir (~10 MB, bağımlılık yok).

İleride backup/restore gibi özellikler aynı binary'ye eklenecek şekilde tasarlandı.

## Neden Go?

- **Tek statik binary**: kurulum yok, `scp` edip çalıştırırsın; Mac, Linux, Windows için çapraz derleme tek komut.
- **Hızlı ve az bellek**: 2 milyon satırlık tablo diff'i ~4 saniye, en yüksek bellek ~12 MB (testte ölçüldü).
- **pgx**: Go'nun en hızlı ve en olgun PostgreSQL sürücüsü.
- **Web arayüzü binary'ye gömülü** (`embed`), ayrı bir frontend sunucusu gerekmiyor.
- Backup/restore için gereken streaming, sıkıştırma, S3 gibi işler Go ekosisteminde hazır.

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
| `--from`, `--to` | Bağlantı cümleleri (veya `PGTOOL_FROM`, `PGTOOL_TO`) |
| `--mode one-way\|two-way` | Tek yönlü (A → B) veya çift yönlü |
| `--conflict from\|to\|skip\|newer:<kolon>` | Çift yönde iki tarafta da değişmiş satır/şema için kim kazanır |
| `--schema-only`, `--data-only` | Sadece şema veya sadece veri |
| `--include`, `--exclude` | Tablo filtresi, glob: `public.*`, `orders`, `audit_*` |
| `--drop` | Tek yönde: A'da olmayan şema nesnelerini B'den sil |
| `--delete` | Tek yönde: A'da olmayan satırları B'den sil |
| `--fire-triggers` | Satır yazarken kullanıcı trigger'ları çalışsın (varsayılan: kapalı) |
| `--batch` | Batch başına satır (varsayılan 2000) |

## Nasıl çalışır

**Şema**: Her iki veritabanının katalogu okunur (şemalar, extension'lar, enum'lar, sequence'lar, tablolar, kolonlar, PK/UNIQUE/CHECK/FK/EXCLUDE constraint'leri, index'ler, view ve materialized view'lar, fonksiyon/prosedürler, trigger'lar). Farklar `ekle / değiştir / sil` olarak sınıflanır ve bağımlılık sırasına göre DDL üretilir. DDL'ler tek transaction içinde uygulanır.

**Veri**: Primary key'i olan her tablo için iki taraftan `PK + md5(satır)` akışı aynı sırayla çekilir ve Go'da merge-join yapılır. Tablo ne kadar büyük olursa olsun bellek sabit kalır; sadece farklı olan anahtarlar batch'ler halinde tutulur. Farklı satırlar `unnest` ile toplu `INSERT ... ON CONFLICT DO UPDATE` ve `DELETE` olarak yazılır. Okuma modunda 4 tablo paralel karşılaştırılır.

**Yazma**: Veri her veritabanında tek transaction içinde yazılır. Varsayılan olarak `session_replication_role = replica` kullanılır (trigger'lar ve FK kontrolleri çalışmaz, kopyalanan satırlar birebir aynı kalır). Kullanıcının bu yetkisi yoksa tablolar FK sırasına göre yazılır. Yazma sonunda serial/identity sequence'ları tablodaki en büyük değerin ilerisine alınır, böylece yeni insert'ler çakışmaz.

### Çift yönlü sync kuralları

- Sadece bir tarafta olan nesne/satır diğer tarafa kopyalanır.
- İki tarafta da olup farklı olanlar `--conflict` ile çözülür: `from` (A kazanır), `to` (B kazanır), `skip` (dokunma, raporla), `newer:<kolon>` (o kolondaki zaman/sayı değeri büyük olan kazanır; şema farkları için `skip` gibi davranır).
- **Silme yapılmaz**: durum tutmadan "B'de silinmiş satır" ile "A'ya yeni eklenmiş satır" ayırt edilemez. Bu yüzden `--drop` ve `--delete` sadece tek yönde çalışır.

## Bilinen sınırlar (v0.1)

- Primary key'i olmayan tablolar veri sync'inde atlanır (raporda görünür).
- Partition'lı tablolarda sadece ana tablo yönetilir, partition'lar oluşturulmaz.
- Identity/generated kolon tanımı değişikliği otomatik uygulanmaz, raporda "manual change needed" olarak çıkar.
- Rol, yetki (GRANT), RLS policy, yorum, domain ve composite type henüz karşılaştırılmıyor.
- Çift yönde iki veritabanının commit'i ayrıdır: hedef commit olduktan sonra kaynak commit'i başarısız olursa yarım kalabilir.

## Web arayüzü

`pgtool serve` varsayılan olarak sadece `127.0.0.1`'de dinler. Arayüz bağlantı cümlelerini sadece tarayıcı oturumunda tutar. Uzak bir sunucuda açacaksan önüne kimlik doğrulamalı bir proxy koymadan dışarı açma: arayüz veritabanına yazabilir.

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
internal/engine/     şema + veri akışını birleştirir (CLI ve web ortak kullanır)
internal/web/        HTTP API ve gömülü arayüz
```
