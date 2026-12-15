#!/usr/bin/env python3
"""Regenerate the pinned Imba grammar without evaluating project code."""

from grammarutil import choice, generate, literal, opt, seq, symbol


def imba(grammar):
    rules = grammar["rules"]
    # Keep the carriage return out of raw argument and string tokens.
    # Otherwise a trailing "do" may disappear into the raw argument list.
    for token in rules["parenless_call_statement_raw_tail"]["content"]["members"]:
        token["value"] = token["value"].replace(r"\n", r"\r\n")
    for kind in ("double_string", "triple_string", "template_string", "triple_template_string"):
        fragment = rules["unescaped_" + kind + "_fragment"]["content"]["content"]
        fragment["value"] = fragment["value"].replace(r"\n", r"\r\n")
    rules["string_newline_fragment"]["content"]["content"]["value"] = r"\r?\n[^\S\r\n]*"

    # A nested suite may be a tag label or the surrounding code block.
    grammar["conflicts"].append(["_statement_block", "block"])
    # Keep the first dot of 0...10 in the range operator.
    decimal = rules["number"]["content"]["members"][2]["members"][0]["members"]
    assert decimal[1] == literal(".") and decimal[2]["type"] == "CHOICE"
    decimal[2] = decimal[2]["members"][0]

    # An indented object may mix comma and newline separators.
    obj = rules["object"]["content"]["members"][2]["members"]
    assert obj[0] == literal("{") and obj[1] == symbol("_indent")
    pair = obj[2]["members"][1]["content"]["members"]
    pair[0] = choice(pair[0], literal(","))

    # Accept modern optional chaining and a conditional postfix update.
    rules["optional_chain"] = choice(literal(".."), literal("?."))
    body = rules["postfix_condition_statement"]["content"]["members"][0]["content"]
    body["members"].append(symbol("update_expression"))
    inline = rules["_arrow_inline_body"]["content"]["members"]
    inline.append(seq(choice(literal("if"), literal("unless")), symbol("expression_statement"),
                      literal("then"), symbol("_inline_statement")))

    # A trailing plus continues the same expression across indentation.
    rules["binary_operator"]["members"].append({"type": "PATTERN", "value": r"\+[ \t]*\r?\n[ \t]+"})
    # The final element can itself close a nested block on dedent.
    rows = rules["array"]["members"][1]["members"][2]
    row = rows["content"]["content"]["members"][0]
    rows["type"] = "REPEAT"
    rules["array"]["members"][1]["members"].insert(3, choice(row, {"type": "BLANK"}))
    obj = rules["member_expression"]["content"]["members"][0]
    obj["content"] = choice(obj["content"], symbol("new_expression"))

    # Keep the raw attribute fallback out of interpolated expressions.
    attr = rules["tag_value_raw"]["content"]
    attr["value"] = attr["value"].replace("[^", r"[^\{\}")

    # A postfix bang must be adjacent to the callee.
    bang = rules["bang_expression"]["content"]["members"]
    bang[1] = {"type": "IMMEDIATE_TOKEN", "content": literal("!")}

    # At the start of a statement, @name(args) can be a decorator or
    # a call. Prefer a valid decorator, while preserving self calls in
    # expression contexts, including bare calls in method bodies.
    at = {"type": "ALIAS", "content": symbol("identifier"),
          "named": True, "value": "at_property_identifier"}
    callee = {"type": "FIELD", "name": "function", "content": at}
    args = {"type": "FIELD", "name": "arguments", "content": symbol("arguments")}
    call = {"type": "PREC", "value": "call", "content": seq(literal("@"), callee, args)}
    rules["call_expression"]["members"].append({"type": "PREC_DYNAMIC", "value": -1, "content": call})
    grammar["conflicts"].append(["decorator_call_expression", "call_expression"])

    # The same callee also accepts the postfix form @name!.
    bang[0]["content"]["members"].append(symbol("at_property_identifier"))
    rules["bang_expression"] = choice(rules["bang_expression"], {
        "type": "PREC", "value": "call", "content": seq(literal("@"), callee, bang[1])})

    # In inline HTML, leave each tag and braced expression visible.
    def token(pattern, immediate=False):
        return {"type": "IMMEDIATE_TOKEN" if immediate else "TOKEN",
                "content": {"type": "PATTERN", "value": pattern}}

    close = r"(</[A-Za-z][\w.:-]*>)+"
    rules["closing_tag"] = token(close)
    rules["statement"]["members"][0]["members"].append(symbol("closing_tag"))
    rules["tag_text"] = token(
        r"[ \t]*([^<{}()\r\n]+" + close +
        r"|[A-Z][\w-]*[, ·][^{}()\[\]<>\r\n]*)", True)
    rules["tag_label"] = seq(choice(literal("for"), literal("return"),
                                    seq(symbol("_reserved_identifier"), symbol("identifier"))),
                              symbol("_suite"))
    rules["tag_binding"] = seq({"type": "IMMEDIATE_TOKEN", "content": literal("{")},
                               symbol("expression_statement"), literal("}"))
    tail = opt(token(r"[ \t]+[^<>\r\n{}]+", True))
    suffix = choice(symbol("_suite"), seq(symbol("tag_binding"), tail), {"type": "BLANK"})
    mixed = {"type": "PREC_RIGHT", "value": 1, "content": seq(symbol("tag_text"), suffix)}
    content = rules["tag_statement"]["content"]["members"][2]["members"][1]["members"][0]["content"]
    content["members"].extend([mixed, symbol("tag_binding"), symbol("tag_label"), symbol("for_statement")])


if __name__ == "__main__":
    generate(
        "imba", "imba/tree-sitter-imba", "",
        "19185dc5137c8fffe356bcada4b5d52cee5922c3", "0.19.5", ["--no-bindings"], imba,
    )
