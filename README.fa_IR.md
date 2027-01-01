# uq-ui — پنل یونیک

**پنل وب نسل جدید Xray.** فدراسیون چندسروری، داشبورد مدرن React و کامل‌ترین
پوشش پروتکل‌ها — همه در یک باینری مستقل.

[![Release](https://img.shields.io/github/v/release/Miladizadpanah/UniQue?color=10b981)](https://github.com/Miladizadpanah/UniQue/releases)
[![License](https://img.shields.io/badge/license-GPL--3.0-10b981)](LICENSE)

🌐 [English](README.md) | **فارسی**

## نصب با یک خط

```bash
curl -fsSL https://raw.githubusercontent.com/Miladizadpanah/UniQue/main/install.sh | sudo bash
```

سپس پنل را باز کنید، حساب مدیر بسازید و اینباندها را اضافه کنید. مدیریت کامل
از ترمینال با منوی داخلی:

```bash
uq-ui
```

به‌روزرسانی از داخل پنل (**تنظیمات ← به‌روزرسانی**) یا با اجرای دوباره نصب‌کننده.

## قابلیت‌ها

- **فدراسیون چندسروری** — مدیریت ناوگان سرورها از یک هاب: اینباندهای میزبانی‌شده
  روی نود، IP خروجی هر نود، ثبت سلامت، حساب ترافیک و همگام‌سازی خودکار.
- **کامل‌ترین پوشش پروتکل** — VLESS + REALITY (XTLS Vision)، VMess، Trojan،
  Shadowsocks-2022، Hysteria2، TUIC v5، MTProto Fake-TLS، WireGuard،
  AmneziaWG 2.0 (فضای کاربر — بدون نیاز به ماژول کرنل) و سرور OpenVPN مدیریت‌شده.
- **داشبورد مدرن** — React 19 + Ant Design 6 با هویت تیره زمردی، نمودار زنده،
  اتصال دستگاه به کلاینت (HWID)، عملیات گروهی و گروه‌های کلاینت.
- **سابسکریپشن برای همه** — لینک اشتراک برای Xray، sing-box، mihomo/Clash و
  بیشتر، همراه QR کد برای هر کلاینت.
- **ربات‌ها و هشدارها** — ربات Telegram و Discord برای اقدامات مدیریتی، سقف
  ترافیک و هشدار انقضا؛ اعلان WeChat Work؛ وبهوک هشدار ترافیک.
- **اتوماسیون امنیتی** — Fail2ban داخلی برای محدودسازی IP، TLS با ACME و تمدید
  خودکار، توکن API، نقش‌های چندمدیره، گزارش ممیزی و یکپارچگی MCP.
- **ذخیره‌سازی منعطف** — SQLite به‌صورت پیش‌فرض، PostgreSQL برای ناوگان؛
  ریست زمان‌بندی‌شده ترافیک، بکاپ و مهاجرت تک‌دستوری.

### نقشه راه (در حال انتقال از پنل یونیک قدیمی)

L2TP/IPsec (strongSwan + xl2tpd)، SSTP، تونل SSH، خروجی WARP، ماژول
نمایندگی/فروشگاه و مدیر SSL پیشرفته در حال انتقال به این معماری هستند و در
نسخه‌های 3.4.x آینده منتشر می‌شوند.

## داکر

```bash
docker compose up -d
```

ایمیج‌ها در `ghcr.io/miladizadpanah/uq-ui` منتشر می‌شوند.

## مستندات

مستندات کامل — نصب، پیکربندی، بهره‌برداری و مرجع کامل API — در
[`docs/`](docs/README.md) قرار دارد.

## حمایت مالی

اگر این پروژه برایتان مفید است، از توسعه آن حمایت کنید:

🔹 USDT-BEP20: `0xC26dbBB64eA5AD8BfF1cFa6063eEC2660bD8167d`
🔹 USDT-TRC20: `TPdzJd2N13ziufwsYtroD5GsWPJ5ca65bC`
🔹 USDT-ERC20: `0xC26dbBB64eA5AD8BfF1cFa6063eEC2660bD8167d`

## مجوز

GPL-3.0 — فایل [LICENSE](LICENSE) را ببینید.
