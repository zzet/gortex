---
type: regex
# The three real callers and nothing else: shop/reports.py only mentions the name.
pattern: 'Callers:[\W\d]*place_order[\W\d]+preview_quote[\W\d]+render_invoice\W*$'
---
