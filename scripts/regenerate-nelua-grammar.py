#!/usr/bin/env python3
"""Regenerate the pinned Nelua grammar without evaluating project code."""

from grammarutil import choice, generate, literal, opt, seq, symbol


def nelua(grammar):
    rules = grammar["rules"]
    # A preprocessed parameter may also occupy a type position.
    grammar["conflicts"].append(["function_body", "_type_simple"])
    # Allow interpolated members, jump labels and type expressions.
    for rule, i in ((rules["member_expression"]["content"], 2),
                   (rules["goto_statement"], 1), (rules["label_statement"], 1)):
        assert rule["members"][i] == symbol("_name")
        rule["members"][i] = choice(symbol("_name"), symbol("preprocess_name"))
    rules["_type_simple"]["members"].append(symbol("preprocess_expression"))

    # Parse the compound syntax extension without loading any project code.
    rules["syntax_directive"] = {"type": "PATTERN", "value": r"#syntax[ \t]+[^\r\n]*"}
    rules["_statement"]["members"].append(symbol("syntax_directive"))
    assignment = rules["assignment_statement"]["members"]
    assert assignment[1] == literal("=")
    ops = ("=", "+=", "-=", "*=", "/=", "//=", "%=", "..=", "&=", "|=", "<<=", ">>=")
    assignment[1] = choice(*(literal(op) for op in ops))

    # Names and parameters can also be injected by the preprocessor.
    name = choice(symbol("_name"), symbol("preprocess_name"))
    decl = rules["declaration_name"]["content"]["members"]
    decl[0] = decl[1]["content"]["members"][1] = name
    fn = rules["function_declaration"]["members"]
    fn[2]["content"]["members"].append(symbol("preprocess_name"))
    fn[3]["members"][0]["members"][1] = name
    rules["_stat_member"]["content"]["members"][2] = name
    for group, value in ((assignment[0], "preprocess_name"),
                         (rules["function_body"]["members"][1]["members"][0], "preprocess_expression")):
        first, repeat = group["members"]
        first["members"].append(symbol(value))
        repeat["content"]["members"][1] = first

    # Calling convention annotations and long strings in annotations.
    rules["function_type"]["content"]["members"].insert(
        1, choice(symbol("annotations"), {"type": "BLANK"}))
    rules["annotation"]["members"][1]["members"][0]["members"].append(symbol("long_string"))

    # Lua whitespace escape and fractional hexadecimal and binary literals.
    for pattern in rules["string"]["content"]["members"]:
        pattern["value"] = pattern["value"].replace(r"\\(.|", r"\\(z[ \t\r\n]*|.|")
    for pattern, digits in zip(rules["number"]["content"]["members"], ("[0-9a-fA-F]", "[01]")):
        before = digits + r"+(\." + digits + "*)?"
        pattern["value"] = pattern["value"].replace(before, f"({before}|\\.{digits}+)")

    nelua_extensions(grammar)


def nelua_extensions(grammar):
    # Compiler extension directives are parsed as data. Describing these
    # constructs explicitly preserves the syntax tree of the Nelua body.
    rules = grammar["rules"]
    # Extension keywords remain usable as identifiers. Let Tree-sitter
    # disambiguate complete statements and expressions in context.
    for kind in ("guard_statement", "bend2_statement", "choose_expression",
                 "times_statement", "unless_statement", "let_statement",
                 "lambda_expression", "collect_expression"):
        grammar["conflicts"].append(["_name", kind])
    grammar["conflicts"].extend([["block"], ["_expression", "interpolated_string"],
                                 ["repeat_statement", "until_statement"]])

    def comma_list(item):
        return seq(item, {"type": "REPEAT", "content": seq(literal(","), item)})

    def statement(kind, *items):
        rules[kind] = seq(*items)
        rules["_statement"]["members"].append(symbol(kind))

    contextual = rules["_name"]["members"][1]["content"]["members"]
    contextual.extend(map(literal, ("guard", "bend2")))
    statement("guard_statement", literal("guard"), symbol("_expression"),
              literal("else"), opt(symbol("block")), literal("end"))
    binding = seq(symbol("_name"),
                  opt(literal("("), opt(comma_list(symbol("_type"))), literal(")"),
                      literal(":"), opt(literal("io")), symbol("_type")),
                  opt(literal("gpu_at"), symbol("arguments")))
    statement("bend2_statement", literal("bend2"),
              opt(choice(*map(literal, ("auto", "gpu", "nelua", "cpu")))),
              literal("("), comma_list(binding), literal(")"),
              choice(symbol("long_string"), symbol("do_statement")))

    def expression(kind, *items):
        rules[kind] = seq(*items)
        rules["_expression"]["members"].append(symbol(kind))

    contextual.extend(map(literal, ("choose", "loop", "times", "unless", "let", "fn", "using", "collect")))
    expr, ident = symbol("_expression"), symbol("_name")
    do = symbol("do_statement")
    statement("loop_statement", literal("loop"), do)
    statement("times_statement", literal("times"), expr, opt(literal("as"), ident), do)
    statement("until_statement", literal("until"), expr, do)
    statement("unless_statement", literal("unless"), expr, literal("then"),
              opt(symbol("block")), opt(literal("else"), opt(symbol("block"))), literal("end"))
    statement("using_statement", literal("using"), ident, literal("="), expr, do)
    pattern = comma_list(seq(ident, opt(literal("="), ident)))
    statement("let_statement", literal("let"),
              choice(seq(literal("{"), pattern, literal("}")),
                     seq(literal("["), pattern, literal("]"))), literal("="), expr)
    expression("choose_expression", literal("choose"), expr, literal("then"),
               expr, literal("else"), expr, literal("end"))
    expression("collect_expression", literal("collect"), literal("("), symbol("_type"), literal(";"),
               ident, literal("="), expr, literal(","), expr, opt(literal(","), expr),
               opt(literal("when"), expr), literal("=>"), expr, literal(")"))
    expression("interpolated_string", literal("$"), symbol("string"))
    expression("lambda_expression", literal("fn"), *rules["function_body"]["members"][:4],
               literal("=>"), expr)
    rules["lambda_expression"] = {
        "type": "PREC_RIGHT", "value": 0, "content": rules["lambda_expression"]
    }

    operators = {1: ("||", "|>"), 2: ("&&",), 3: ("!=",), 14: ("**",)}
    for rule in rules["binary_expression"]["members"]:
        if alternatives := operators.get(rule["value"]):
            op = rule["content"]["members"][1]
            op["content"] = choice(op["content"], *map(literal, alternatives))


if __name__ == "__main__":
    generate(
        "nelua", "Spaceghost/nelua", "tools/tree-sitter-nelua/",
        "bf878dccbbd36331f99047ae9e4f366c8ad34b22", "0.25.10", ["--abi", "15"], nelua,
    )
