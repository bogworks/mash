**mash's own copies of SAP signing, and of checking registrations and stored mail, are removed: those go through the SAP Go SDK.**
Nothing changes on the wire or in what you see: headers, `id_sig` values and the verdicts on them are the same, except that an `id_sig` with a line break in it, which mash never writes, is now refused.
