FROM python:3.12-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    DATA_DIR=/app/data \
    HOST=0.0.0.0 \
    PORT=8787

WORKDIR /app
COPY requirements.txt .
RUN pip install --no-cache-dir -r requirements.txt
COPY app.py .
COPY templates ./templates
RUN mkdir -p /app/data

EXPOSE 8787
CMD ["gunicorn", "--workers", "1", "--threads", "4", "--bind", "0.0.0.0:8787", "--timeout", "60", "app:app"]
