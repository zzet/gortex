#!/usr/bin/env bash
# Creates the workspace every case runs in: a small Python order service.
# `claude plugin eval --scaffold` runs it in the empty workspace, with HOME set
# to the run's temporary home. main_test.go holds the facts the graders
# rely on; change both together.
set -euo pipefail

mkdir shop
touch shop/__init__.py

cat > shop/pricing.py <<'PY'
"""Shipping prices."""

ZONE_MULTIPLIER = {
    "local": 1.0,
    "national": 1.2,
    "express": 1.5,
}


def zone_multiplier(zone):
    return ZONE_MULTIPLIER[zone]


def quote_total(weight_kg, zone):
    return round((4.0 + weight_kg * 2.0) * zone_multiplier(zone), 2)
PY

cat > shop/storage.py <<'PY'
"""Order storage."""

ORDERS = []


def save_order(row):
    ORDERS.append(row)
    return len(ORDERS)
PY

cat > shop/checkout.py <<'PY'
"""Turns a cart into a stored order."""

from shop.pricing import quote_total
from shop.storage import save_order


def check_cart(cart):
    if cart["weight_kg"] <= 0:
        raise ValueError("empty cart")


def place_order(cart):
    total = quote_total(cart["weight_kg"], cart["zone"])
    return save_order({"cart": cart, "total": total})


def submit_cart(cart):
    check_cart(cart)
    return place_order(cart)
PY

cat > shop/invoices.py <<'PY'
"""Invoice text."""

from shop.pricing import quote_total


def render_invoice(order):
    amount = quote_total(order["weight_kg"], order["zone"])
    return f"Amount due: {amount:.2f}"
PY

cat > shop/cli.py <<'PY'
"""Command line entry points."""

from shop.pricing import quote_total


def preview_quote(argv):
    print(quote_total(float(argv[0]), argv[1]))
PY

# Names quote_total in text only. A text search reports it; it is no caller.
cat > shop/reports.py <<'PY'
"""Daily report. Stored totals come from quote_total and are not recomputed."""

from shop.storage import ORDERS


def daily_report():
    return sum(order["total"] for order in ORDERS)
PY

git init -q .
git add shop
git -c user.name=eval -c user.email=eval@example.com -c commit.gpgsign=false \
  commit -q -m "Order service"

# Claude Code sets these for the session but not for this script. Without them
# track would start a daemon under ~/.gortex, and the session's hook and server
# would look below these directories, start a second one and find no repository.
export XDG_CONFIG_HOME="$HOME/.config" XDG_DATA_HOME="$HOME/.local/share" XDG_CACHE_HOME="$HOME/.cache"

# The temporary home starts with no tracked repository. In an untracked
# directory Gortex refuses graph calls and its hooks stand down, so without
# this step a run would measure setup, not routing. The name must differ from
# the top folder: with both called shop, shop/pricing.py reads as pricing.py in
# the repository shop.
gortex track --name orders --loading-wait 50s --wait --wait-timeout 50s .
