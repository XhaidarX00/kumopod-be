# KumoPod Backend (Golang + Supabase PostgreSQL + Redis)

Backend modular monolith Golang untuk **KumoPod Cloud & AI Gateway**, sudah dikonfigurasi langsung untuk **Supabase PostgreSQL** (`QueryExecModeSimpleProtocol`, kompatibel Transaction Pooler port `6543` & Session Pooler port `5432`) + **Redis** + **Multi-Provider AI Key Rotator** + **Docker Compose**.

## Quick Start

```bash
cp .env.example .env
# Edit .env -> isi DATABASE_URL dari Supabase Dashboard (Connect -> URI)
docker compose up -d --build
```

Verifikasi:
```bash
curl http://localhost:8080/healthz
```

## Akun Seed Otomatis
- **Demo User:** `user@kumopod.dev` / `demo1234` (saldo awal Rp 120.000)
- **Demo Admin:** `admin@kumopod.dev` / `admin1234`
- **Voucher Awal:** `KUMO50K`, `WELCOME25K`, `DEV100K`

Lihat `IMPLEMENTASI_BACKEND_KE_FRONTEND.md` untuk panduan menyambungkan ke `kumopod-frontend`.
