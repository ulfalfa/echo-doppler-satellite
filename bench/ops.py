import sys
from tflite import Model, BuiltinOperator
names = {v: k for k, v in vars(BuiltinOperator).items() if not k.startswith("_")}
m = Model.GetRootAsModel(open(sys.argv[1], "rb").read(), 0)
codes = []
for i in range(m.OperatorCodesLength()):
    oc = m.OperatorCodes(i)
    code = max(oc.BuiltinCode(), oc.DeprecatedBuiltinCode())
    codes.append(names.get(code, str(code)))
g = m.Subgraphs(0)
used = {}
for i in range(g.OperatorsLength()):
    n = codes[g.Operators(i).OpcodeIndex()]
    used[n] = used.get(n, 0) + 1
print(used)
