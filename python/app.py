from __future__ import annotations

import atexit
import os
import sqlite3
import threading
from datetime import datetime, timedelta, timezone
from decimal import Decimal, InvalidOperation
from functools import wraps
from pathlib import Path
from typing import Any
from zoneinfo import ZoneInfo

import requests
from apscheduler.schedulers.background import BackgroundScheduler
from cryptography.fernet import Fernet, InvalidToken
from flask import Flask, jsonify, redirect, render_template, request, session, url_for

BASE_DIR = Path(__file__).resolve().parent
DATA_DIR = Path(os.getenv("DATA_DIR", BASE_DIR / "data"))
DATA_DIR.mkdir(parents=True, exist_ok=True)
DB_PATH = DATA_DIR / "deepseek_balance.db"
FERNET_KEY_PATH = DATA_DIR / "fernet.key"
FLASK_SECRET_PATH = DATA_DIR / "flask.secret"

DEEPSEEK_BASE_URL = os.getenv("DEEPSEEK_BASE_URL", "https://api.deepseek.com").rstrip("/")
APP_TIMEZONE_NAME = os.getenv("APP_TIMEZONE", "Asia/Shanghai")
APP_PASSWORD = os.getenv("APP_PASSWORD", "")
REQUEST_TIMEOUT = int(os.getenv("REQUEST_TIMEOUT", "20"))

try:
    APP_TIMEZONE = ZoneInfo(APP_TIMEZONE_NAME)
except Exception:
    APP_TIMEZONE_NAME = "UTC"
    APP_TIMEZONE = ZoneInfo("UTC")

app = Flask(__name__)


def load_or_create_secret(path: Path, length: int = 48) -> bytes:
    if path.exists():
        return path.read_bytes().strip()
    value = os.urandom(length).hex().encode("ascii")
    path.write_bytes(value)
    try:
        path.chmod(0o600)
    except OSError:
        pass
    return value


app.secret_key = load_or_create_secret(FLASK_SECRET_PATH).decode("ascii")
app.config.update(
    SESSION_COOKIE_HTTPONLY=True,
    SESSION_COOKIE_SAMESITE="Lax",
    SESSION_COOKIE_SECURE=os.getenv("SESSION_COOKIE_SECURE", "false").lower() == "true",
)


def get_db() -> sqlite3.Connection:
    conn = sqlite3.connect(DB_PATH, timeout=30)
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute("PRAGMA foreign_keys=ON")
    return conn


def init_db() -> None:
    with get_db() as conn:
        conn.executescript(
            """
            CREATE TABLE IF NOT EXISTS settings (
                id INTEGER PRIMARY KEY CHECK (id = 1),
                encrypted_api_key BLOB,
                key_hint TEXT,
                interval_minutes INTEGER NOT NULL DEFAULT 60,
                enabled INTEGER NOT NULL DEFAULT 1,
                last_checked_at TEXT,
                last_status TEXT,
                last_error TEXT,
                created_at TEXT NOT NULL,
                updated_at TEXT NOT NULL
            );

            CREATE TABLE IF NOT EXISTS balance_snapshots (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                checked_at TEXT NOT NULL,
                is_available INTEGER NOT NULL,
                currency TEXT NOT NULL,
                total_balance TEXT NOT NULL,
                granted_balance TEXT NOT NULL,
                topped_up_balance TEXT NOT NULL
            );

            CREATE INDEX IF NOT EXISTS idx_snapshots_currency_time
            ON balance_snapshots(currency, checked_at);
            """
        )
        now = utc_now_iso()
        conn.execute(
            """
            INSERT OR IGNORE INTO settings
            (id, interval_minutes, enabled, created_at, updated_at)
            VALUES (1, 60, 1, ?, ?)
            """,
            (now, now),
        )


def get_fernet() -> Fernet:
    if not FERNET_KEY_PATH.exists():
        FERNET_KEY_PATH.write_bytes(Fernet.generate_key())
        try:
            FERNET_KEY_PATH.chmod(0o600)
        except OSError:
            pass
    return Fernet(FERNET_KEY_PATH.read_bytes().strip())


def encrypt_key(api_key: str) -> bytes:
    return get_fernet().encrypt(api_key.encode("utf-8"))


def decrypt_key(token: bytes | str | None) -> str | None:
    if not token:
        return None
    if isinstance(token, str):
        token = token.encode("utf-8")
    try:
        return get_fernet().decrypt(token).decode("utf-8")
    except InvalidToken as exc:
        raise RuntimeError("无法解密已保存的 API Key，请检查 data/fernet.key 是否被替换。") from exc


def utc_now() -> datetime:
    return datetime.now(timezone.utc)


def utc_now_iso() -> str:
    return utc_now().isoformat(timespec="seconds")


def parse_decimal(value: Any) -> Decimal:
    try:
        return Decimal(str(value))
    except (InvalidOperation, ValueError, TypeError) as exc:
        raise ValueError(f"无效金额：{value!r}") from exc


def require_login(view):
    @wraps(view)
    def wrapped(*args, **kwargs):
        if APP_PASSWORD and not session.get("authenticated"):
            if request.path.startswith("/api/"):
                return jsonify({"ok": False, "error": "未登录"}), 401
            return redirect(url_for("login"))
        return view(*args, **kwargs)

    return wrapped


@app.route("/login", methods=["GET", "POST"])
def login():
    if not APP_PASSWORD:
        return redirect(url_for("index"))
    error = None
    if request.method == "POST":
        if request.form.get("password", "") == APP_PASSWORD:
            session["authenticated"] = True
            return redirect(url_for("index"))
        error = "密码错误"
    return render_template("login.html", error=error)


@app.post("/logout")
def logout():
    session.clear()
    return redirect(url_for("login"))


@app.get("/")
@require_login
def index():
    return render_template("index.html", timezone_name=APP_TIMEZONE_NAME)


def read_settings() -> sqlite3.Row:
    with get_db() as conn:
        row = conn.execute("SELECT * FROM settings WHERE id = 1").fetchone()
    if row is None:
        raise RuntimeError("设置记录不存在")
    return row


def fetch_deepseek_balance(api_key: str) -> dict[str, Any]:
    response = requests.get(
        f"{DEEPSEEK_BASE_URL}/user/balance",
        headers={
            "Accept": "application/json",
            "Authorization": f"Bearer {api_key}",
        },
        timeout=REQUEST_TIMEOUT,
    )
    if response.status_code != 200:
        detail = response.text.strip()
        if len(detail) > 400:
            detail = detail[:400] + "…"
        raise RuntimeError(f"DeepSeek 返回 HTTP {response.status_code}: {detail or '无响应内容'}")

    try:
        payload = response.json()
    except ValueError as exc:
        raise RuntimeError("DeepSeek 返回了非 JSON 响应") from exc

    infos = payload.get("balance_infos")
    if not isinstance(infos, list) or not infos:
        raise RuntimeError("响应中缺少 balance_infos")

    normalized_infos = []
    for item in infos:
        if not isinstance(item, dict):
            continue
        currency = str(item.get("currency", "")).upper().strip()
        if not currency:
            continue
        normalized_infos.append(
            {
                "currency": currency,
                "total_balance": str(parse_decimal(item.get("total_balance", "0"))),
                "granted_balance": str(parse_decimal(item.get("granted_balance", "0"))),
                "topped_up_balance": str(parse_decimal(item.get("topped_up_balance", "0"))),
            }
        )

    if not normalized_infos:
        raise RuntimeError("响应中没有有效余额数据")

    return {
        "is_available": bool(payload.get("is_available")),
        "balance_infos": normalized_infos,
    }


check_lock = threading.Lock()


def perform_balance_check() -> dict[str, Any]:
    if not check_lock.acquire(blocking=False):
        raise RuntimeError("已有一次余额查询正在进行")
    try:
        settings = read_settings()
        api_key = decrypt_key(settings["encrypted_api_key"])
        if not api_key:
            raise RuntimeError("尚未保存 DeepSeek API Key")

        payload = fetch_deepseek_balance(api_key)
        checked_at = utc_now_iso()
        with get_db() as conn:
            for info in payload["balance_infos"]:
                conn.execute(
                    """
                    INSERT INTO balance_snapshots
                    (checked_at, is_available, currency, total_balance, granted_balance, topped_up_balance)
                    VALUES (?, ?, ?, ?, ?, ?)
                    """,
                    (
                        checked_at,
                        1 if payload["is_available"] else 0,
                        info["currency"],
                        info["total_balance"],
                        info["granted_balance"],
                        info["topped_up_balance"],
                    ),
                )
            conn.execute(
                """
                UPDATE settings
                SET last_checked_at = ?, last_status = 'success', last_error = NULL, updated_at = ?
                WHERE id = 1
                """,
                (checked_at, checked_at),
            )
        return {"checked_at": checked_at, **payload}
    except Exception as exc:
        now = utc_now_iso()
        with get_db() as conn:
            conn.execute(
                """
                UPDATE settings
                SET last_checked_at = ?, last_status = 'error', last_error = ?, updated_at = ?
                WHERE id = 1
                """,
                (now, str(exc), now),
            )
        raise
    finally:
        check_lock.release()


def scheduled_balance_check() -> None:
    try:
        perform_balance_check()
    except Exception:
        app.logger.exception("定时查询 DeepSeek 余额失败")


scheduler = BackgroundScheduler(timezone=APP_TIMEZONE_NAME, daemon=True)


def reschedule_job() -> None:
    settings = read_settings()
    scheduler.remove_all_jobs()
    if settings["enabled"] and settings["encrypted_api_key"]:
        scheduler.add_job(
            scheduled_balance_check,
            trigger="interval",
            minutes=int(settings["interval_minutes"]),
            id="deepseek-balance-check",
            max_instances=1,
            coalesce=True,
            replace_existing=True,
            next_run_time=utc_now() + timedelta(seconds=5),
        )


def scheduler_info() -> dict[str, Any]:
    job = scheduler.get_job("deepseek-balance-check")
    return {
        "running": job is not None,
        "next_run_time": job.next_run_time.isoformat(timespec="seconds") if job and job.next_run_time else None,
    }


@app.get("/api/settings")
@require_login
def api_get_settings():
    row = read_settings()
    return jsonify(
        {
            "ok": True,
            "settings": {
                "has_api_key": bool(row["encrypted_api_key"]),
                "key_hint": row["key_hint"],
                "interval_minutes": row["interval_minutes"],
                "enabled": bool(row["enabled"]),
                "last_checked_at": row["last_checked_at"],
                "last_status": row["last_status"],
                "last_error": row["last_error"],
                "timezone": APP_TIMEZONE_NAME,
                "base_url": DEEPSEEK_BASE_URL,
                **scheduler_info(),
            },
        }
    )


@app.post("/api/settings")
@require_login
def api_save_settings():
    data = request.get_json(silent=True) or {}
    api_key = str(data.get("api_key", "")).strip()
    try:
        interval_minutes = int(data.get("interval_minutes", 60))
    except (TypeError, ValueError):
        return jsonify({"ok": False, "error": "查询间隔必须是整数"}), 400
    if interval_minutes < 5 or interval_minutes > 1440:
        return jsonify({"ok": False, "error": "查询间隔必须在 5–1440 分钟之间"}), 400

    enabled = bool(data.get("enabled", True))
    current = read_settings()
    if not api_key and not current["encrypted_api_key"]:
        return jsonify({"ok": False, "error": "请输入 DeepSeek API Key"}), 400

    now = utc_now_iso()
    encrypted_api_key = current["encrypted_api_key"]
    key_hint = current["key_hint"]
    if api_key:
        if len(api_key) < 8:
            return jsonify({"ok": False, "error": "API Key 格式过短"}), 400
        encrypted_api_key = encrypt_key(api_key)
        key_hint = f"{api_key[:4]}••••{api_key[-4:]}"

    with get_db() as conn:
        conn.execute(
            """
            UPDATE settings
            SET encrypted_api_key = ?, key_hint = ?, interval_minutes = ?, enabled = ?, updated_at = ?
            WHERE id = 1
            """,
            (encrypted_api_key, key_hint, interval_minutes, 1 if enabled else 0, now),
        )
    reschedule_job()
    return jsonify({"ok": True, "message": "配置已保存", "scheduler": scheduler_info()})


@app.post("/api/check-now")
@require_login
def api_check_now():
    try:
        result = perform_balance_check()
        return jsonify({"ok": True, "result": result})
    except Exception as exc:
        return jsonify({"ok": False, "error": str(exc)}), 502


def fetch_snapshots_since(start_utc: datetime) -> list[dict[str, Any]]:
    start_iso = start_utc.isoformat(timespec="seconds")
    with get_db() as conn:
        rows = conn.execute(
            """
            SELECT * FROM balance_snapshots
            WHERE checked_at >= ?
            ORDER BY currency, checked_at ASC, id ASC
            """,
            (start_iso,),
        ).fetchall()
        currencies = conn.execute("SELECT DISTINCT currency FROM balance_snapshots").fetchall()
        for currency_row in currencies:
            previous = conn.execute(
                """
                SELECT * FROM balance_snapshots
                WHERE currency = ? AND checked_at < ?
                ORDER BY checked_at DESC, id DESC LIMIT 1
                """,
                (currency_row["currency"], start_iso),
            ).fetchone()
            if previous:
                rows = [previous, *rows]

    unique = {}
    for row in rows:
        unique[row["id"]] = dict(row)
    return sorted(unique.values(), key=lambda x: (x["currency"], x["checked_at"], x["id"]))


def daily_statistics(rows: list[dict[str, Any]], days: int) -> list[dict[str, Any]]:
    today = datetime.now(APP_TIMEZONE).date()
    first_day = today - timedelta(days=days - 1)
    grouped: dict[str, list[dict[str, Any]]] = {}
    for row in rows:
        grouped.setdefault(row["currency"], []).append(row)

    result: list[dict[str, Any]] = []
    for currency, items in grouped.items():
        previous: dict[str, Any] | None = None
        buckets: dict[str, dict[str, Any]] = {}
        for item in items:
            checked = datetime.fromisoformat(item["checked_at"]).astimezone(APP_TIMEZONE)
            day = checked.date()
            total = parse_decimal(item["total_balance"])
            if day >= first_day:
                key = day.isoformat()
                bucket = buckets.setdefault(
                    key,
                    {
                        "date": key,
                        "currency": currency,
                        "opening_balance": None,
                        "closing_balance": None,
                        "estimated_usage": Decimal("0"),
                        "balance_increase": Decimal("0"),
                        "samples": 0,
                    },
                )
                if bucket["opening_balance"] is None:
                    bucket["opening_balance"] = (
                        parse_decimal(previous["total_balance"]) if previous else total
                    )
                bucket["closing_balance"] = total
                bucket["samples"] += 1
                if previous:
                    delta = parse_decimal(previous["total_balance"]) - total
                    if delta > 0:
                        bucket["estimated_usage"] += delta
                    elif delta < 0:
                        bucket["balance_increase"] += -delta
            previous = item

        for bucket in buckets.values():
            result.append(
                {
                    **bucket,
                    "opening_balance": str(bucket["opening_balance"] or Decimal("0")),
                    "closing_balance": str(bucket["closing_balance"] or Decimal("0")),
                    "estimated_usage": str(bucket["estimated_usage"]),
                    "balance_increase": str(bucket["balance_increase"]),
                }
            )

    return sorted(result, key=lambda x: (x["date"], x["currency"]), reverse=True)


def window_usage(rows: list[dict[str, Any]], start_utc: datetime) -> dict[str, str]:
    grouped: dict[str, list[dict[str, Any]]] = {}
    for row in rows:
        grouped.setdefault(row["currency"], []).append(row)
    totals: dict[str, Decimal] = {}
    for currency, items in grouped.items():
        previous = None
        for item in items:
            checked = datetime.fromisoformat(item["checked_at"])
            total = parse_decimal(item["total_balance"])
            if previous and checked >= start_utc:
                delta = parse_decimal(previous["total_balance"]) - total
                if delta > 0:
                    totals[currency] = totals.get(currency, Decimal("0")) + delta
            previous = item
    return {currency: str(value) for currency, value in totals.items()}


@app.get("/api/dashboard")
@require_login
def api_dashboard():
    try:
        days = max(1, min(int(request.args.get("days", "30")), 180))
    except ValueError:
        days = 30

    start_local = datetime.now(APP_TIMEZONE) - timedelta(days=days + 1)
    rows = fetch_snapshots_since(start_local.astimezone(timezone.utc))

    latest: dict[str, dict[str, Any]] = {}
    for row in rows:
        latest[row["currency"]] = row

    now = utc_now()
    today_start_local = datetime.combine(datetime.now(APP_TIMEZONE).date(), datetime.min.time(), tzinfo=APP_TIMEZONE)
    usage_today = window_usage(rows, today_start_local.astimezone(timezone.utc))
    usage_24h = window_usage(rows, now - timedelta(hours=24))

    chart_rows = [
        {
            "checked_at": row["checked_at"],
            "currency": row["currency"],
            "total_balance": row["total_balance"],
            "granted_balance": row["granted_balance"],
            "topped_up_balance": row["topped_up_balance"],
        }
        for row in rows[-1000:]
    ]

    with get_db() as conn:
        history = [
            dict(row)
            for row in conn.execute(
                """
                SELECT * FROM balance_snapshots
                ORDER BY checked_at DESC, id DESC LIMIT 30
                """
            ).fetchall()
        ]

    return jsonify(
        {
            "ok": True,
            "dashboard": {
                "latest": list(latest.values()),
                "usage_today": usage_today,
                "usage_24h": usage_24h,
                "daily": daily_statistics(rows, days),
                "chart": chart_rows,
                "history": history,
                "timezone": APP_TIMEZONE_NAME,
            },
        }
    )


@app.delete("/api/history")
@require_login
def api_clear_history():
    with get_db() as conn:
        conn.execute("DELETE FROM balance_snapshots")
    return jsonify({"ok": True, "message": "历史记录已清空"})


@app.get("/health")
def health():
    return jsonify({"ok": True, "time": utc_now_iso()})


init_db()
scheduler.start()
reschedule_job()
atexit.register(lambda: scheduler.shutdown(wait=False) if scheduler.running else None)


if __name__ == "__main__":
    app.run(
        host=os.getenv("HOST", "127.0.0.1"),
        port=int(os.getenv("PORT", "8787")),
        debug=False,
        use_reloader=False,
        threaded=True,
    )
